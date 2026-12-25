// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for child runs' lineage, the ancestor lock, the tree reads, the tree's token ledger and the
// retention hold. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// childOf is a run for parent's tree: lineage set as the create path sets it.
func childOf(parent types.AgentRun, state types.RunState) types.AgentRun {
	c := newRun(state)
	pid, root := parent.ID, parent.ID
	if parent.RootRunID != nil {
		root = *parent.RootRunID
	}
	c.ParentRunID, c.RootRunID, c.ChildDepth = &pid, &root, parent.ChildDepth+1
	return c
}

// setRunState moves a run to state; an ended state is stamped with an end time and a gone sandbox.
func setRunState(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, state types.RunState) {
	t.Helper()
	retentionExec(t, pool, `UPDATE agent_runs SET state = $2, ended_at = now(), sandbox_ref = '' WHERE id = $1`, id, string(state))
}

// treeOf persists a chain root -> child -> grandchild -> great-grandchild, all RUNNING, and returns it by depth.
func treeOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool) []types.AgentRun {
	t.Helper()
	chain := []types.AgentRun{persistRun(t, ctx, pool, newRun(types.RunRunning))}
	for range 3 {
		chain = append(chain, persistRun(t, ctx, pool, childOf(chain[len(chain)-1], types.RunRunning)))
	}
	return chain
}

func runIDs(runs []types.AgentRun) []uuid.UUID {
	out := make([]uuid.UUID, len(runs))
	for i, r := range runs {
		out[i] = r.ID
	}
	return out
}

func sameRunOrder(got []types.AgentRun, want ...types.AgentRun) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].ID != want[i].ID {
			return false
		}
	}
	return true
}

func TestCreateChildRunStoresLineage(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	root := persistRun(t, ctx, pool, newRun(types.RunRunning))
	child := persistRun(t, ctx, pool, childOf(root, types.RunRunning))
	got, err := st.GetRun(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentRunID == nil || *got.ParentRunID != root.ID || got.RootRunID == nil || *got.RootRunID != root.ID || got.ChildDepth != 1 {
		t.Fatalf("lineage did not round-trip: parent %v root %v depth %d", got.ParentRunID, got.RootRunID, got.ChildDepth)
	}
	back, err := st.GetRun(ctx, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.ParentRunID != nil || back.RootRunID != nil || back.ChildDepth != 0 {
		t.Fatalf("a run no run started reads a lineage: %+v %+v %d", back.ParentRunID, back.RootRunID, back.ChildDepth)
	}
}

func TestCreateChildRunRefusedUnderEndedAncestor(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)

	parent := persistRun(t, ctx, pool, newRun(types.RunRunning))
	setRunState(t, pool, parent.ID, types.RunKilled)
	orphan := childOf(parent, types.RunRunning)
	if _, err := st.CreateRun(ctx, orphan); !errors.Is(err, store.ErrRunParentEnded) {
		t.Fatalf("a child of a KILLED parent: %v, want ErrRunParentEnded", err)
	}
	if runExists(t, pool, orphan.ID) {
		t.Error("a refused child left its row")
	}

	chain := treeOf(t, ctx, pool)[:3]
	setRunState(t, pool, chain[0].ID, types.RunKilled)
	deep := childOf(chain[2], types.RunRunning)
	if _, err := st.CreateRun(ctx, deep); !errors.Is(err, store.ErrRunParentEnded) {
		t.Fatalf("a child under a RUNNING parent with a KILLED grandparent: %v, want ErrRunParentEnded", err)
	}
	if runExists(t, pool, deep.ID) {
		t.Error("a refused grandchild left its row")
	}
}

// A child under a RUNNING parent or grandparent whose lease ended (lost_reason 'ended') is refused and leaves no row;
// an outage mark alone does not refuse it.
func TestCreateChildRunRefusedUnderLeaseEndedAncestor(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	mark := func(id uuid.UUID, reason types.LostReason) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET lost_at = now(), lost_reason = $2 WHERE id = $1`, id, string(reason)); err != nil {
			t.Fatal(err)
		}
	}

	parent := persistRun(t, ctx, pool, newRun(types.RunRunning))
	mark(parent.ID, types.LostEnded)
	child := childOf(parent, types.RunRunning)
	if _, err := st.CreateRun(ctx, child); !errors.Is(err, store.ErrRunParentEnded) {
		t.Fatalf("a child of a RUNNING parent whose lease ended: %v, want ErrRunParentEnded", err)
	}
	if runExists(t, pool, child.ID) {
		t.Error("a refused child left its row")
	}

	chain := treeOf(t, ctx, pool)[:3]
	mark(chain[0].ID, types.LostEnded)
	deep := childOf(chain[2], types.RunRunning)
	if _, err := st.CreateRun(ctx, deep); !errors.Is(err, store.ErrRunParentEnded) {
		t.Fatalf("a child under a RUNNING parent with a lease-ended grandparent: %v, want ErrRunParentEnded", err)
	}
	if runExists(t, pool, deep.ID) {
		t.Error("a refused grandchild left its row")
	}

	outage := persistRun(t, ctx, pool, newRun(types.RunRunning))
	mark(outage.ID, types.LostOutage)
	if _, err := st.CreateRun(ctx, childOf(outage, types.RunRunning)); err != nil {
		t.Fatalf("a child of a parent kept in an outage: %v, want it admitted", err)
	}
}

func TestCreateChildRunRefusesWrongLineage(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	root := persistRun(t, ctx, pool, newRun(types.RunRunning))

	wrongDepth := childOf(root, types.RunRunning)
	wrongDepth.ChildDepth = 2
	if _, err := st.CreateRun(ctx, wrongDepth); !errors.Is(err, store.ErrRunParentEnded) {
		t.Fatalf("depth 2 under a depth-0 parent: %v, want ErrRunParentEnded", err)
	}
	wrongRoot := childOf(root, types.RunRunning)
	other := uuid.New()
	wrongRoot.RootRunID = &other
	if _, err := st.CreateRun(ctx, wrongRoot); !errors.Is(err, store.ErrRunParentEnded) {
		t.Fatalf("a root that is not the parent's: %v, want ErrRunParentEnded", err)
	}
	for _, r := range []types.AgentRun{wrongDepth, wrongRoot} {
		if runExists(t, pool, r.ID) {
			t.Errorf("a refused child %s left its row", r.ID)
		}
	}
}

func TestChildLineageCheck(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	root := persistRun(t, ctx, pool, newRun(types.RunRunning))
	a := persistRun(t, ctx, pool, newRun(types.RunRunning))
	b := persistRun(t, ctx, pool, newRun(types.RunRunning))
	for name, q := range map[string]struct {
		sql string
		id  uuid.UUID
	}{
		"parent set, root NULL": {`UPDATE agent_runs SET parent_run_id = $2 WHERE id = $1`, a.ID},
		"depth 4":               {`UPDATE agent_runs SET parent_run_id = $2, root_run_id = $2, child_depth = 4 WHERE id = $1`, b.ID},
	} {
		_, err := pool.Exec(ctx, q.sql, q.id, root.ID)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.ConstraintName != "agent_runs_child_lineage_check" {
			t.Errorf("%s: %v, want agent_runs_child_lineage_check", name, err)
		}
	}
}

func TestRunAncestorsNearestFirst(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	chain := treeOf(t, ctx, pool)
	got, err := st.RunAncestors(ctx, chain[3].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !sameRunOrder(got, chain[2], chain[1], chain[0]) {
		t.Fatalf("ancestors %v, want %v", runIDs(got), runIDs([]types.AgentRun{chain[2], chain[1], chain[0]}))
	}
	if got, err = st.RunAncestors(ctx, chain[0].ID); err != nil || len(got) != 0 {
		t.Fatalf("a root's ancestors: %v %v", runIDs(got), err)
	}
}

// TestRunLiveDescendantsDeepestFirst also pins what a kill's wait for the tree skips (docs/operations/monitoring.md):
// an ended child that still holds its sandbox, and a KILLED one with no sandbox reference stored.
func TestRunLiveDescendantsDeepestFirst(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	chain := treeOf(t, ctx, pool)
	ended := persistRun(t, ctx, pool, childOf(chain[0], types.RunRunning))
	retentionExec(t, pool, `UPDATE agent_runs SET state = 'COMPLETED', sandbox_ref = 'sandbox-0' WHERE id = $1`, ended.ID)
	unrecorded := persistRun(t, ctx, pool, childOf(chain[0], types.RunRunning))
	retentionExec(t, pool, `UPDATE agent_runs SET state = 'KILLED', sandbox_ref = '' WHERE id = $1`, unrecorded.ID)
	held := persistRun(t, ctx, pool, childOf(chain[0], types.RunRunning))
	retentionExec(t, pool, `UPDATE agent_runs SET state = 'KILLED', sandbox_ref = 'sandbox-1' WHERE id = $1`, held.ID)

	got, err := st.RunLiveDescendants(ctx, chain[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("live descendants %v, want the chain below the root and the KILLED run with a sandbox", runIDs(got))
	}
	if got[0].ID != chain[3].ID || got[1].ID != chain[2].ID {
		t.Errorf("not deepest first: %v", runIDs(got))
	}
	for _, r := range got {
		if r.ID == ended.ID {
			t.Error("a COMPLETED child is listed")
		}
		if r.ID == unrecorded.ID {
			t.Error("a KILLED child with no sandbox reference is listed")
		}
	}
	var sawHeld bool
	for _, r := range got {
		sawHeld = sawHeld || r.ID == held.ID
	}
	if !sawHeld {
		t.Error("a KILLED child with its sandbox still held is not listed")
	}
}

func TestOrphanChildRuns(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)

	// root -> a (running) -> b (running); root -> c (running). root is COMPLETED.
	root := persistRun(t, ctx, pool, newRun(types.RunRunning))
	a := persistRun(t, ctx, pool, childOf(root, types.RunRunning))
	b := persistRun(t, ctx, pool, childOf(a, types.RunRunning))
	c := persistRun(t, ctx, pool, childOf(root, types.RunRunning))
	setRunState(t, pool, root.ID, types.RunCompleted)
	live := persistRun(t, ctx, pool, newRun(types.RunRunning))
	liveChild := persistRun(t, ctx, pool, childOf(live, types.RunRunning))

	// kept -> keptChild: kept reached its own end and is still RUNNING (lost_reason 'ended').
	kept := persistRun(t, ctx, pool, newRun(types.RunRunning))
	keptChild := persistRun(t, ctx, pool, childOf(kept, types.RunRunning))
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET lost_at = now(), lost_reason = $2 WHERE id = $1`, kept.ID, string(types.LostEnded)); err != nil {
		t.Fatal(err)
	}

	got, err := st.OrphanChildRuns(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uuid.UUID]bool{}
	for _, r := range got {
		seen[r.ID] = true
	}
	if !seen[a.ID] || !seen[c.ID] {
		t.Errorf("a RUNNING child of a COMPLETED parent is not listed: %v", runIDs(got))
	}
	if seen[b.ID] {
		t.Error("a RUNNING child of a RUNNING parent under a COMPLETED grandparent is listed")
	}
	if seen[liveChild.ID] {
		t.Error("a RUNNING child of a RUNNING parent is listed")
	}
	if !seen[keptChild.ID] {
		t.Errorf("a RUNNING child of a RUNNING parent that reached its own end is not listed: %v", runIDs(got))
	}
	if got, err = st.OrphanChildRuns(ctx, 1); err != nil || len(got) != 1 {
		t.Fatalf("limit 1: %d rows, %v", len(got), err)
	}

	// Paged one a page, each orphan comes once in (created_at, id) order, and the page after the last full one is
	// short with no cursor, so the next pass starts from the oldest.
	all, err := st.OrphanChildRuns(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	var paged []uuid.UUID
	var after *store.SweepCursor
	for range len(all) + 1 {
		page, next, err := st.OrphanChildRunsAfter(ctx, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page {
			paged = append(paged, r.ID)
		}
		if next == nil {
			break
		}
		after = next
	}
	if want := runIDs(all); !slices.Equal(paged, want) {
		t.Errorf("paged one a page: %v, want %v", paged, want)
	}
}

func treeUsage(vendor, state, reason string, in, out, cacheRead, cacheWrite int64) egress.ModelUsage {
	return egress.ModelUsage{CallID: uuid.New(), Vendor: vendor, Host: "api.example.test", Model: "m", Input: in, Output: out,
		CacheRead: cacheRead, CacheWrite: cacheWrite, State: state, Reason: reason}
}

func ledger(t *testing.T, st store.PG, root uuid.UUID) (int64, bool) {
	t.Helper()
	tokens, exhausted, err := st.RunTreeLedger(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	return tokens, exhausted
}

func TestTreeLedgerAddsOnStoredRowsOnly(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	root := persistRun(t, ctx, pool, newRun(types.RunRunning))
	child := persistRun(t, ctx, pool, childOf(root, types.RunRunning))

	if tokens, exhausted := ledger(t, st, root.ID); tokens != 0 || exhausted {
		t.Fatalf("a tree with no usage reads %d %v", tokens, exhausted)
	}
	store1 := func(runID uuid.UUID, u egress.ModelUsage) {
		t.Helper()
		if ok, err := st.InsertModelUsage(ctx, runID, u, "", time.Now(), ""); err != nil || !ok {
			t.Fatalf("InsertModelUsage: %v %v", ok, err)
		}
	}
	store1(child.ID, treeUsage("openai", "counted", "", 10, 5, 0, 0))
	store1(child.ID, treeUsage("openai", "counted", "", 3, 2, 0, 0))
	store1(root.ID, treeUsage("openai", "counted", "", 100, 0, 0, 0))
	if tokens, exhausted := ledger(t, st, root.ID); tokens != 120 || exhausted {
		t.Fatalf("two rows of one child and one of the root: %d %v, want 120 false", tokens, exhausted)
	}
	if tokens, _ := ledger(t, st, child.ID); tokens != 0 {
		t.Errorf("a child has a ledger of its own: %d", tokens)
	}

	replay := treeUsage("openai", "counted", "", 1000, 0, 0, 0)
	store1(child.ID, replay)
	if ok, err := st.InsertModelUsage(ctx, child.ID, replay, "", time.Now(), ""); err != nil || ok {
		t.Fatalf("a replayed call id: %v %v, want not stored", ok, err)
	}
	if tokens, _ := ledger(t, st, root.ID); tokens != 1120 {
		t.Fatalf("a replayed call id added to the ledger: %d, want 1120", tokens)
	}

	store1(child.ID, treeUsage("anthropic", "counted", "", 1, 1, 7, 9))
	if tokens, exhausted := ledger(t, st, root.ID); tokens != 1138 || exhausted {
		t.Fatalf("an anthropic row with cache tokens: %d %v, want 1138 false", tokens, exhausted)
	}

	for _, tc := range []struct{ name, state, reason string }{
		{"uncounted", "uncounted", "no_usage"},
		{"partial stream_cut", "partial", "stream_cut"},
		{"partial body_oversize", "partial", "body_oversize"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := persistRun(t, ctx, pool, newRun(types.RunRunning))
			store1(r.ID, treeUsage("openai", tc.state, tc.reason, 4, 4, 0, 0))
			if tokens, exhausted := ledger(t, st, r.ID); tokens != 8 || !exhausted {
				t.Fatalf("%s: %d %v, want 8 true", tc.name, tokens, exhausted)
			}
		})
	}
}

func TestTreeLedgerSaturates(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	root := persistRun(t, ctx, pool, newRun(types.RunRunning))
	if ok, err := st.InsertModelUsage(ctx, root.ID, treeUsage("openai", "counted", "", 1, 0, 0, 0), "", time.Now(), ""); err != nil || !ok {
		t.Fatalf("seed row: %v %v", ok, err)
	}
	retentionExec(t, pool, `UPDATE run_tree_model_tokens SET tokens = $2 WHERE root_run_id = $1`, root.ID, int64(math.MaxInt64-5))
	if ok, err := st.InsertModelUsage(ctx, root.ID, treeUsage("openai", "counted", "", 4, 6, 0, 0), "", time.Now(), ""); err != nil || !ok {
		t.Fatalf("saturating row: %v %v", ok, err)
	}
	if tokens, _ := ledger(t, st, root.ID); tokens != math.MaxInt64 {
		t.Fatalf("a ledger at MaxInt64-5 plus 10 reads %d, want MaxInt64", tokens)
	}
}

// A first run older than the ledger (child runs came with it) has usage the ledger never added: the row starts from
// that usage when it is made, by a later usage row of the tree or by a child's budget, and only then.
func TestTreeLedgerStartsFromUsageStoredBeforeIt(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	store1 := func(t *testing.T, runID uuid.UUID, u egress.ModelUsage) {
		t.Helper()
		if ok, err := st.InsertModelUsage(ctx, runID, u, "", time.Now(), ""); err != nil || !ok {
			t.Fatalf("InsertModelUsage: %v %v", ok, err)
		}
	}
	// older is a first run whose rows were stored before its tree had a ledger row.
	older := func(t *testing.T, rows ...egress.ModelUsage) types.AgentRun {
		t.Helper()
		root := persistRun(t, ctx, pool, newRun(types.RunRunning))
		for _, u := range rows {
			store1(t, root.ID, u)
		}
		retentionExec(t, pool, `DELETE FROM run_tree_model_tokens WHERE root_run_id = $1`, root.ID)
		return root
	}
	t.Run("a child's usage", func(t *testing.T) {
		// 800 for openai, whose cache counts are not charged, and 110 for anthropic, whose are.
		root := older(t, treeUsage("openai", "counted", "", 500, 300, 40, 40), treeUsage("anthropic", "counted", "", 100, 0, 7, 3))
		child := persistRun(t, ctx, pool, childOf(root, types.RunRunning))
		store1(t, child.ID, treeUsage("openai", "counted", "", 300, 0, 0, 0))
		if tokens, exhausted := ledger(t, st, root.ID); tokens != 1210 || exhausted {
			t.Fatalf("the first run's 910 and the child's 300: %d %v, want 1210 false", tokens, exhausted)
		}
		store1(t, child.ID, treeUsage("openai", "counted", "", 5, 0, 0, 0))
		if tokens, _ := ledger(t, st, root.ID); tokens != 1215 {
			t.Fatalf("a second child row: %d, want 1215 (the first run's usage counted once)", tokens)
		}
	})
	t.Run("a child's budget", func(t *testing.T) {
		root := older(t, treeUsage("openai", "counted", "", 900, 0, 0, 0))
		for _, maxTokens := range []int64{1000, 2000} {
			if err := st.SetRunTreeRootMax(ctx, root.ID, maxTokens); err != nil {
				t.Fatal(err)
			}
			if tokens, exhausted := ledger(t, st, root.ID); tokens != 900 || exhausted {
				t.Fatalf("budget %d kept: %d %v, want 900 false", maxTokens, tokens, exhausted)
			}
		}
		child := persistRun(t, ctx, pool, childOf(root, types.RunRunning))
		store1(t, child.ID, treeUsage("openai", "counted", "", 200, 0, 0, 0))
		if tokens, _ := ledger(t, st, root.ID); tokens != 1100 {
			t.Fatalf("a child row after the budget: %d, want 1100", tokens)
		}
	})
	t.Run("an uncounted row", func(t *testing.T) {
		root := older(t, treeUsage("openai", "uncounted", "no_usage", 0, 0, 0, 0))
		store1(t, root.ID, treeUsage("openai", "counted", "", 10, 0, 0, 0))
		if tokens, exhausted := ledger(t, st, root.ID); tokens != 10 || !exhausted {
			t.Fatalf("an older uncounted row: %d %v, want 10 true", tokens, exhausted)
		}
	})
}

// A ledger an older release made at 0 for a first run that spent before the ledger existed (its first child's budget
// row), which the child then charged, reads the child's tokens alone. The upgrade's reconcile (0715) and a later
// child's budget raise it once to the tree's whole usage, 60 and 40, and never lower it.
func TestTreeLedgerReconcilesAPartialLedger(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	store1 := func(t *testing.T, runID uuid.UUID, u egress.ModelUsage) {
		t.Helper()
		if ok, err := st.InsertModelUsage(ctx, runID, u, "", time.Now(), ""); err != nil || !ok {
			t.Fatalf("InsertModelUsage: %v %v", ok, err)
		}
	}
	partial := func(t *testing.T) types.AgentRun {
		t.Helper()
		root := persistRun(t, ctx, pool, newRun(types.RunRunning))
		store1(t, root.ID, treeUsage("openai", "counted", "", 60, 0, 0, 0))
		retentionExec(t, pool, `DELETE FROM run_tree_model_tokens WHERE root_run_id = $1`, root.ID)
		retentionExec(t, pool, `INSERT INTO run_tree_model_tokens (root_run_id, root_max_tokens) VALUES ($1, 1000)`, root.ID)
		child := persistRun(t, ctx, pool, childOf(root, types.RunRunning))
		store1(t, child.ID, treeUsage("openai", "counted", "", 40, 0, 0, 0))
		if tokens, _ := ledger(t, st, root.ID); tokens != 40 {
			t.Fatalf("the partial ledger reads %d, want 40", tokens)
		}
		return root
	}
	t.Run("the upgrade", func(t *testing.T) {
		root := partial(t)
		sql, err := os.ReadFile("../db/migrations/0715_run_tree_ledger_reconcile.sql")
		if err != nil {
			t.Fatal(err)
		}
		for run := 1; run <= 2; run++ {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("run %d of the reconcile: %v", run, err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if tokens, exhausted := ledger(t, st, root.ID); tokens != 100 || exhausted {
				t.Fatalf("after run %d of the reconcile: %d %v, want 100 false", run, tokens, exhausted)
			}
		}
	})
	t.Run("a child's budget", func(t *testing.T) {
		root := partial(t)
		for _, maxTokens := range []int64{1000, 2000} {
			if err := st.SetRunTreeRootMax(ctx, root.ID, maxTokens); err != nil {
				t.Fatal(err)
			}
			if tokens, _ := ledger(t, st, root.ID); tokens != 100 {
				t.Fatalf("budget %d kept: %d, want 100", maxTokens, tokens)
			}
		}
	})
	t.Run("never lowered", func(t *testing.T) {
		root := partial(t)
		retentionExec(t, pool, `UPDATE run_tree_model_tokens SET tokens = 500 WHERE root_run_id = $1`, root.ID)
		if err := st.SetRunTreeRootMax(ctx, root.ID, 1000); err != nil {
			t.Fatal(err)
		}
		if tokens, _ := ledger(t, st, root.ID); tokens != 500 {
			t.Fatalf("a ledger above its usage: %d, want it kept at 500", tokens)
		}
	})
}

func TestTreeLedgerOnSpoolReplay(t *testing.T) {
	_, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	u := treeUsage("openai", "counted", "", 12, 3, 0, 0)
	row.Decision.RuleSource = "llm:usage"
	row.Decision.Usage = &u
	row.Decision.Request.Time = time.Now().UTC().Truncate(time.Microsecond)
	row = rehashSpoolRow(t, row)
	if first, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || !first {
		t.Fatalf("replay: %v %v", first, err)
	}
	if tokens, exhausted := ledger(t, st, run.ID); tokens != 15 || exhausted {
		t.Fatalf("a replayed usage row moved the ledger to %d %v, want 15 false", tokens, exhausted)
	}
}

func TestRetentionHoldsParentWithChild(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	parent := persistRun(t, ctx, pool, newRun(types.RunRunning))
	child := persistRun(t, ctx, pool, childOf(parent, types.RunRunning))
	endRun(t, pool, parent.ID, types.RunCompleted, 40)
	endRun(t, pool, child.ID, types.RunCompleted, 40)

	if n := deleteExpired(t, st, 100); n != 1 {
		t.Fatalf("first sweep deleted %d runs, want 1 (the child)", n)
	}
	if runExists(t, pool, child.ID) || !runExists(t, pool, parent.ID) {
		t.Fatalf("after the first sweep: child exists %v, parent exists %v", runExists(t, pool, child.ID), runExists(t, pool, parent.ID))
	}
	if n := deleteExpired(t, st, 100); n != 1 || runExists(t, pool, parent.ID) {
		t.Fatalf("second sweep deleted %d runs, parent still there %v", n, runExists(t, pool, parent.ID))
	}
}

func TestCreateQueuedRunRefusesChild(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	root := persistRun(t, ctx, pool, newRun(types.RunRunning))
	child := childOf(root, types.RunQueued)
	pid := uuid.New()
	child.RunnerPoolID = &pid
	_, err := st.CreateQueuedRun(ctx, child, store.RunQueueEntry{}, 0)
	if err == nil || !strings.Contains(err.Error(), "a child run is never queued") {
		t.Fatalf("CreateQueuedRun of a child: %v", err)
	}
	if runExists(t, pool, child.ID) {
		t.Error("a refused queued child left its row")
	}
}

func TestChildRunInheritsParentToolDigests(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	parent := persistRun(t, ctx, pool, newRun(types.RunRunning))
	hex := func(c string) string { return strings.Repeat(c, 64) }
	for _, d := range [][3]string{{"srv-a", hex("a"), "sha256:" + hex("1")}, {"srv-b", hex("b"), "sha256:" + hex("2")}} {
		retentionExec(t, pool, `INSERT INTO run_mcp_tool_digests (run_id, server_key, name_sha256, first_digest) VALUES ($1, $2, $3, $4)`,
			parent.ID, d[0], d[1], d[2])
	}
	child := persistRun(t, ctx, pool, childOf(parent, types.RunRunning))
	rows, err := pool.Query(ctx, `SELECT server_key, name_sha256, first_digest FROM run_mcp_tool_digests WHERE run_id = $1 ORDER BY server_key`, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got [][3]string
	for rows.Next() {
		var d [3]string
		if err := rows.Scan(&d[0], &d[1], &d[2]); err != nil {
			t.Fatal(err)
		}
		got = append(got, d)
	}
	if len(got) != 2 || got[0] != [3]string{"srv-a", hex("a"), "sha256:" + hex("1")} || got[1] != [3]string{"srv-b", hex("b"), "sha256:" + hex("2")} {
		t.Fatalf("the child's tool pins %v, want the parent's two rows", got)
	}

	setRunState(t, pool, parent.ID, types.RunKilled)
	refused := childOf(parent, types.RunRunning)
	if _, err := st.CreateRun(ctx, refused); !errors.Is(err, store.ErrRunParentEnded) {
		t.Fatalf("a child of a KILLED parent: %v, want ErrRunParentEnded", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_mcp_tool_digests WHERE run_id = $1`, refused.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused child left %d tool pins (%v)", n, err)
	}
}
