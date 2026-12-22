// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrRunParentEnded refuses a child run's insert: its parent or another ancestor has ended, or its lineage does
// not follow its parent's.
var ErrRunParentEnded = errors.New("store: the run's parent or an ancestor has ended")

// ErrRunChildDepth refuses a child run's insert that the lineage CHECK of 0704 refused: it is deeper than a tree goes,
// or its lineage columns disagree. The create checks the depth before the insert, so this is a race or a bug.
var ErrRunChildDepth = errors.New("store: the run is deeper than a tree goes")

// RunTrees reads child runs' trees. PG implements it.
type RunTrees interface {
	// RunAncestors is id's ancestors, nearest first (at most three).
	RunAncestors(ctx context.Context, id uuid.UUID) ([]types.AgentRun, error)
	// RunLiveDescendants is id's descendants that are not ended, or are KILLED with a sandbox still held,
	// deepest first.
	RunLiveDescendants(ctx context.Context, id uuid.UUID) ([]types.AgentRun, error)
	// OrphanChildRuns is up to limit child runs that are not ended while their parent has.
	OrphanChildRuns(ctx context.Context, limit int) ([]types.AgentRun, error)
	// RunTreeLedger is the tokens a tree's runs have stored and whether an uncounted answer ended its budget;
	// 0 and false with no row.
	RunTreeLedger(ctx context.Context, root uuid.UUID) (tokens int64, exhausted bool, err error)
	// SetRunTreeRootMax keeps the token budget of a tree's first run on its ledger row (made if there is none),
	// replacing any, for the hold of a tree whose first run has ended and dropped its proxy config. maxTokens
	// must be above 0.
	SetRunTreeRootMax(ctx context.Context, root uuid.UUID, maxTokens int64) error
	// RunTreeRootMax is the budget SetRunTreeRootMax kept; 0 with no row or none kept.
	RunTreeRootMax(ctx context.Context, root uuid.UUID) (int64, error)
}

var _ RunTrees = PG{}

// maxChildDepth is how many runs a tree holds below its first run (the lineage CHECK of 0704).
const maxChildDepth = 3

// runLeaseEndedSQL is true for a run that reached its own end and is kept RUNNING for its files (lost_reason 'ended'). A
// lost mark of any other reason (an outage) leaves a run able to parent a child.
const runLeaseEndedSQL = `lost_at IS NOT NULL AND lost_reason = '` + string(types.LostEnded) + `'`

// lockRunAncestors locks r's ancestors FOR SHARE, nearest first, and refuses a child whose parent or another
// ancestor has ended (terminal, or its lease ended while it is kept RUNNING, as OrphanChildRuns reads it), or whose
// lineage does not follow its parent's. It is nil for a run with no parent. It runs in
// the child's insert transaction: the kill's compare-and-set updates the parent row, so either the child commits
// first and the kill's descendants read sees it, or the kill commits first and this read sees the parent ended.
func lockRunAncestors(ctx context.Context, q queryRower, r types.AgentRun) error {
	if r.ParentRunID == nil {
		return nil
	}
	if r.RootRunID == nil {
		return ErrRunParentEnded
	}
	id := *r.ParentRunID
	for step := 0; step < maxChildDepth; step++ {
		var parent, root *uuid.UUID
		var depth int
		var live bool
		err := q.QueryRow(ctx, `SELECT parent_run_id, root_run_id, child_depth,
				state IN (`+nonTerminalRunStates+`) AND NOT (`+runLeaseEndedSQL+`) AS live
			FROM agent_runs WHERE id = $1 FOR SHARE`, id).Scan(&parent, &root, &depth, &live)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRunParentEnded
		}
		if err != nil {
			return fmt.Errorf("store: lock the run's ancestors: %w", err)
		}
		if !live {
			return ErrRunParentEnded
		}
		if step == 0 {
			treeRoot := id
			if root != nil {
				treeRoot = *root
			}
			if depth+1 != r.ChildDepth || treeRoot != *r.RootRunID {
				return ErrRunParentEnded
			}
		}
		if parent == nil {
			return nil
		}
		id = *parent
	}
	return nil
}

// copyParentToolDigests copies the parent's MCP tool pins to the child, so a tool a server changed after the parent
// first saw it is told apart for the child too (a child would otherwise see it "first"). It is nil for a run with no
// parent. The insert is wrapped and counted because queryRower has only QueryRow; an error rolls the child's insert
// back with it. The parent holds at most 4096 rows (0702's cap), so the child stays within the same cap.
func copyParentToolDigests(ctx context.Context, q queryRower, runID uuid.UUID, r types.AgentRun) error {
	if r.ParentRunID == nil {
		return nil
	}
	var copied int
	if err := q.QueryRow(ctx, `WITH ins AS (INSERT INTO run_mcp_tool_digests (run_id, server_key, name_sha256, first_digest)
		SELECT $1, server_key, name_sha256, first_digest FROM run_mcp_tool_digests WHERE run_id = $2
		ON CONFLICT DO NOTHING RETURNING 1)
		SELECT count(*) FROM ins`, runID, *r.ParentRunID).Scan(&copied); err != nil {
		return fmt.Errorf("store: copy the parent's tool pins: %w", err)
	}
	return nil
}

// RunAncestors is id's ancestors, nearest first.
func (s PG) RunAncestors(ctx context.Context, id uuid.UUID) ([]types.AgentRun, error) {
	return collect(ctx, s.Pool, "list", "run ancestors", `
		WITH RECURSIVE up(id, n) AS (
			SELECT parent_run_id, 1 FROM agent_runs WHERE id = $1 AND parent_run_id IS NOT NULL
			UNION ALL
			SELECT a.parent_run_id, up.n + 1 FROM agent_runs a JOIN up ON a.id = up.id WHERE a.parent_run_id IS NOT NULL AND up.n < 3)
		SELECT `+runCols+` FROM agent_runs WHERE id IN (SELECT id FROM up) ORDER BY child_depth DESC`, []any{id}, scanRun)
}

// RunLiveDescendants is id's descendants that are not ended, or are KILLED with a sandbox still held, deepest first.
func (s PG) RunLiveDescendants(ctx context.Context, id uuid.UUID) ([]types.AgentRun, error) {
	return collect(ctx, s.Pool, "list", "run descendants", `
		WITH RECURSIVE down(id, n) AS (
			SELECT id, 1 FROM agent_runs WHERE parent_run_id = $1
			UNION ALL
			SELECT a.id, down.n + 1 FROM agent_runs a JOIN down ON a.parent_run_id = down.id WHERE down.n < 3)
		SELECT `+runCols+` FROM agent_runs WHERE id IN (SELECT id FROM down)
			AND (state IN (`+nonTerminalRunStates+`) OR (state = 'KILLED' AND sandbox_ref <> ''))
		ORDER BY child_depth DESC, created_at`, []any{id}, scanRun)
}

// OrphanChildRuns is up to limit child runs that are not ended while their own parent has: a parent in a terminal
// state, or one still RUNNING that reached its own end (lost_reason 'ended', held for its files).
func (s PG) OrphanChildRuns(ctx context.Context, limit int) ([]types.AgentRun, error) {
	runs, _, err := s.OrphanChildRunsAfter(ctx, nil, limit)
	return runs, err
}

// OrphanChildRunPager pages the orphan child runs oldest first, so the sweep's next pass starts after the last row of
// the one before and rows whose end keeps failing do not hold the page against newer ones. PG implements it.
type OrphanChildRunPager interface {
	// OrphanChildRunsAfter is OrphanChildRuns from after (nil for the oldest), in (created_at, id) order. next is
	// the last row of a full page, nil after a short one, so the pass after it starts from the oldest again.
	OrphanChildRunsAfter(ctx context.Context, after *SweepCursor, limit int) (runs []types.AgentRun, next *SweepCursor, err error)
}

var _ OrphanChildRunPager = PG{}

// OrphanChildRunsAfter — see OrphanChildRunPager.
func (s PG) OrphanChildRunsAfter(ctx context.Context, after *SweepCursor, limit int) ([]types.AgentRun, *SweepCursor, error) {
	q := `SELECT ` + runCols + ` FROM agent_runs WHERE id IN (
			SELECT c.id FROM agent_runs c JOIN agent_runs p ON p.id = c.parent_run_id
			WHERE c.parent_run_id IS NOT NULL AND c.state IN (` + nonTerminalRunStates + `) AND (p.state NOT IN (` + nonTerminalRunStates + `)
				OR (p.lost_at IS NOT NULL AND p.lost_reason = '` + string(types.LostEnded) + `')))`
	args := []any{limit}
	if after != nil {
		q += ` AND (created_at, id) > ($2, $3)`
		args = append(args, after.At, after.ID)
	}
	runs, err := collect(ctx, s.Pool, "list", "orphan child runs", q+` ORDER BY created_at, id LIMIT $1`, args, scanRun)
	if err != nil || limit <= 0 || len(runs) < limit {
		return runs, nil, err
	}
	last := runs[len(runs)-1]
	return runs, &SweepCursor{At: last.CreatedAt, ID: last.ID}, nil
}

// RunTreeLedger is the tokens a tree's runs have stored and whether an uncounted answer ended its budget; 0 and
// false with no row.
func (s PG) RunTreeLedger(ctx context.Context, root uuid.UUID) (int64, bool, error) {
	var tokens int64
	var exhausted bool
	err := s.Pool.QueryRow(ctx, `SELECT tokens, exhausted FROM run_tree_model_tokens WHERE root_run_id = $1`, root).Scan(&tokens, &exhausted)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("store: read the run tree's ledger: %w", err)
	}
	return tokens, exhausted, nil
}

// SetRunTreeRootMax — see RunTrees. The usage insert's upsert leaves the column alone, so a row made by usage first
// is filled here. The row's tokens are raised, never lowered, to the charge of every usage row the tree keeps
// (treeUsageSQL): a row made here starts from the usage stored before it, and a row an older release made at 0 for a
// first run that spent before the ledger existed is made whole. The row is locked first, so a usage row stored
// meanwhile either is in that charge or adds itself after it, and no token counts twice.
func (s PG) SetRunTreeRootMax(ctx context.Context, root uuid.UUID, maxTokens int64) error {
	if maxTokens <= 0 {
		return fmt.Errorf("store: keep the run tree's token budget: %d is not above 0", maxTokens)
	}
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM run_tree_model_tokens WHERE root_run_id = $1 FOR UPDATE`, root); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO run_tree_model_tokens (root_run_id, root_max_tokens, tokens, exhausted)
			SELECT t.root, $2::bigint, b.tokens, b.exhausted FROM (SELECT $1::uuid AS root) t CROSS JOIN LATERAL (`+treeUsageSQL+`) b
			ON CONFLICT (root_run_id) DO UPDATE SET root_max_tokens = EXCLUDED.root_max_tokens,
				tokens = GREATEST(run_tree_model_tokens.tokens, EXCLUDED.tokens),
				exhausted = run_tree_model_tokens.exhausted OR EXCLUDED.exhausted`, root, maxTokens)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: keep the run tree's token budget: %w", err)
	}
	return nil
}

// RunTreeRootMax — see RunTrees.
func (s PG) RunTreeRootMax(ctx context.Context, root uuid.UUID) (int64, error) {
	var maxTokens *int64
	err := s.Pool.QueryRow(ctx, `SELECT root_max_tokens FROM run_tree_model_tokens WHERE root_run_id = $1`, root).Scan(&maxTokens)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && maxTokens == nil) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: read the run tree's token budget: %w", err)
	}
	return *maxTokens, nil
}
