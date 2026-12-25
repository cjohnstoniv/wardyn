// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/modelusage"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ModelUsageStore is deliberately not part of Store (like RunWatcherLeaser): widening Store would
// route these calls to the embedded nil interface of every test double. The api layer type-asserts
// it and skips a usage row, or answers 501, when a store lacks it; PG always has it.
type ModelUsageStore interface {
	// InsertModelUsage keeps one row per call id and reports whether this call stored it: a retried
	// POST or a replayed spool finds the id taken and stores nothing. evidence is "" for a row the
	// proxy posted itself, or the run's evidence source for a row a runner replayed. requestPath is the row's
	// request path; only an unknown_shape row keeps it, and only as a url.template.
	InsertModelUsage(ctx context.Context, runID uuid.UUID, u egress.ModelUsage, requestPath string, at time.Time, evidence string) (bool, error)
	// RunModelUsage sums a run's usage rows by vendor, host and model.
	RunModelUsage(ctx context.Context, runID uuid.UUID) (ModelUsageSummary, error)
	// RunOpaqueTunnels counts a run's tunnels to a model host that could not be opened, whose calls are not
	// counted: the egress.allow rows marked model_tunnel, or its llm.scan.bypass rows when there are more.
	RunOpaqueTunnels(ctx context.Context, runID uuid.UUID) (int64, error)
}

var _ ModelUsageStore = PG{}

// ModelUsageGroup is the sum of one run's rows for one vendor, host and model. Tokens are as the
// provider reported them: Anthropic and Bedrock Input excludes cache tokens, OpenAI Input includes
// cached tokens, so the fields are kept apart and never folded together here.
type ModelUsageGroup struct {
	Vendor, Host, Model string
	Input, Output       int64
	CacheRead           int64
	CacheWrite          int64
	Reasoning           int64
	Calls               int64
	UncountedCalls      int64
	PartialCalls        int64
	UncountedReasons    map[string]int64
	// UncountedURLTemplates is the url.template of the group's unknown_shape calls and how many each had: the
	// MaxUncountedURLTemplates most called, the rest summed under "other" with any row stored without one.
	UncountedURLTemplates map[string]int64
}

// MaxUncountedURLTemplates bounds the templates RunModelUsage returns per model line; the rest are "other".
const MaxUncountedURLTemplates = 20

// UncountedReasonOutOfRange is the uncounted reason of the calls of a group whose token counts add up past an
// int64: no exact figure exists to show, so the calls are shown as not counted instead of a cut or wrapped one.
const UncountedReasonOutOfRange = "count_out_of_range"

// Uncounted is g with every call it counted moved to not counted, reason UncountedReasonOutOfRange, and no
// tokens. g's reasons map is copied, not changed.
func (g ModelUsageGroup) Uncounted() ModelUsageGroup {
	reasons := make(map[string]int64, len(g.UncountedReasons)+1)
	maps.Copy(reasons, g.UncountedReasons)
	if n := g.Calls - g.UncountedCalls; n > 0 {
		reasons[UncountedReasonOutOfRange] += n
	}
	return ModelUsageGroup{Vendor: g.Vendor, Host: g.Host, Model: g.Model, Calls: g.Calls, UncountedCalls: g.Calls, UncountedReasons: reasons,
		UncountedURLTemplates: maps.Clone(g.UncountedURLTemplates)}
}

// usageSumsSQL is a group's five token sums over the rows aliased u, then whether any of them is past bigint.
// Postgres adds bigint as numeric, exactly, and casting a larger sum back fails the whole read: each sum is cut to
// bigint before its cast, and a group past it is read as Uncounted, never with the cut figure.
const usageSumsSQL = `LEAST(COALESCE(sum(u.input_tokens),0), 9223372036854775807)::bigint,
		LEAST(COALESCE(sum(u.output_tokens),0), 9223372036854775807)::bigint,
		LEAST(COALESCE(sum(u.cache_read_tokens),0), 9223372036854775807)::bigint,
		LEAST(COALESCE(sum(u.cache_write_tokens),0), 9223372036854775807)::bigint,
		LEAST(COALESCE(sum(u.reasoning_tokens),0), 9223372036854775807)::bigint,
		GREATEST(COALESCE(sum(u.input_tokens),0), COALESCE(sum(u.output_tokens),0), COALESCE(sum(u.cache_read_tokens),0),
			COALESCE(sum(u.cache_write_tokens),0), COALESCE(sum(u.reasoning_tokens),0)) > 9223372036854775807`

// ModelUsageSummary is a run's usage rows grouped, and the time of the newest row (nil with none).
type ModelUsageSummary struct {
	Groups    []ModelUsageGroup
	UpdatedAt *time.Time
}

const insertModelUsageSQL = `WITH ins AS (
	INSERT INTO run_model_usage
	(call_id, run_id, at, vendor, host, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
	 reasoning_tokens, state, reason, evidence_source, url_template)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
	ON CONFLICT (call_id) DO NOTHING
	RETURNING run_id
), tree AS (
	INSERT INTO run_tree_model_tokens (root_run_id, tokens, exhausted)
	SELECT t.root, LEAST(b.tokens::numeric + $16::bigint, 9223372036854775807)::bigint, b.exhausted OR $17::boolean
	FROM (SELECT COALESCE(r.root_run_id, r.id) AS root FROM ins JOIN agent_runs r ON r.id = ins.run_id) t
	CROSS JOIN LATERAL (` + treeBaselineSQL + `) b
	ON CONFLICT (root_run_id) DO UPDATE SET
		tokens = CASE WHEN run_tree_model_tokens.tokens > 9223372036854775807 - $16::bigint
			THEN 9223372036854775807 ELSE run_tree_model_tokens.tokens + $16::bigint END,
		exhausted = run_tree_model_tokens.exhausted OR $17::boolean
)
SELECT count(*) FROM ins`

// treeUsageSQL is the charge of every usage row the runs of the tree whose first run is t.root keep: each row once,
// as treeCharge charges it: input and output, the cache counts too for anthropic and bedrock
// (modelusage.BudgetTokens), and an uncounted or partial row ends the budget.
const treeUsageSQL = `SELECT LEAST(COALESCE(sum(u.input_tokens::numeric + u.output_tokens
		+ CASE WHEN u.vendor IN ('anthropic', 'bedrock') THEN u.cache_read_tokens::numeric + u.cache_write_tokens ELSE 0 END), 0),
		9223372036854775807)::bigint AS tokens,
		COALESCE(bool_or(u.state IN ('uncounted', 'partial')), false) AS exhausted
	FROM agent_runs a JOIN run_model_usage u ON u.run_id = a.id
	WHERE (a.id = t.root OR a.root_run_id = t.root)`

// treeBaselineSQL is treeUsageSQL while the tree has no ledger row: the charge a row starts from when it is made, the
// usage stored before it, which only a first run older than the ledger has (child runs came with it). It reads
// nothing once the row exists, so that usage is counted once, and a row an update adds counts only itself.
const treeBaselineSQL = treeUsageSQL + `
		AND NOT EXISTS (SELECT 1 FROM run_tree_model_tokens l WHERE l.root_run_id = t.root)`

// treeCharge is what a stored usage row adds to its tree's ledger: the tokens a model budget charges for it,
// and whether it ends the tree's token budget, by the rule the control plane charges a run's budget with: an
// answer that could not be counted or was counted only in part.
func treeCharge(u egress.ModelUsage) (int64, bool) {
	n := modelusage.BudgetTokens(u.Vendor, modelusage.Usage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite})
	return n, u.State == string(modelusage.StateUncounted) || u.State == string(modelusage.StatePartial)
}

// ValidModelUsage is the stored shape's floor: a call id to key on, a state the parser's closed set
// names, text within the lengths the proxy cuts to, and no negative count.
func ValidModelUsage(u egress.ModelUsage) bool {
	switch u.State {
	case "counted", "partial", "uncounted":
	default:
		return false
	}
	if len(u.Vendor) > 32 || len(u.Host) > 256 || len(u.Model) > 256 || len(u.Reason) > 64 {
		return false
	}
	return u.CallID != uuid.Nil && u.Input >= 0 && u.Output >= 0 && u.CacheRead >= 0 && u.CacheWrite >= 0 && u.Reasoning >= 0
}

// usageURLTemplate is the url_template a row stores: the request path as a url.template for an uncounted
// unknown_shape row, "" for every other. The control plane templates every row it stores, so a row from an older
// or a forged proxy keeps no raw path. A counted or partial row that names unknown_shape contradicts the pair
// the proxy writes; it is stored as sent, with no template, and never refused: a refusal would stop a runner's
// spool replay on one row. The read counts only uncounted rows (unknownShapeTemplatesSQL), so it adds nothing.
func usageURLTemplate(u egress.ModelUsage, requestPath string) string {
	if u.State != string(modelusage.StateUncounted) || u.Reason != string(modelusage.ReasonUnknownShape) {
		return ""
	}
	return modelusage.URLTemplate(requestPath)
}

// insertModelUsageTx stores u inside tx (a runner's replay) and reports whether it was new.
func insertModelUsageTx(ctx context.Context, tx pgx.Tx, runID uuid.UUID, u egress.ModelUsage, requestPath string, at time.Time, evidence types.RunEvidenceSource) (bool, error) {
	if !ValidModelUsage(u) {
		return false, ErrRunnerSpoolRefused
	}
	tokens, exhausts := treeCharge(u)
	var n int
	if err := tx.QueryRow(ctx, insertModelUsageSQL, u.CallID, runID, at, u.Vendor, u.Host, u.Model, u.Input, u.Output,
		u.CacheRead, u.CacheWrite, u.Reasoning, u.State, u.Reason, string(evidence), usageURLTemplate(u, requestPath),
		tokens, exhausts).Scan(&n); err != nil {
		return false, fmt.Errorf("store: insert model usage: %w", err)
	}
	return n == 1, nil
}

// runnerRowEvents is the audit events a replayed spool row becomes, and whether the row stored a new model
// usage row. A row carrying a model call's token counts is not an egress decision: it is stored in the same
// tx (evidence runner_asserted, like its siblings) and writes no audit row. With drop (PG.ModelUsageOff) the
// row is acknowledged and stored nowhere. A call id already stored stores nothing and reports false. runSpan is the
// run span's own id, and systemHosts the run's Apple service hosts (runnerDecisionEvents).
func runnerRowEvents(ctx context.Context, tx pgx.Tx, runnerID, runID uuid.UUID, runSpan string, systemHosts []string, r runnerspool.Record, drop bool) ([]types.AuditEvent, bool, error) {
	u := r.Decision.Usage
	if u == nil {
		events, err := runnerDecisionEvents(ctx, tx, runnerID, runID, runSpan, systemHosts, r, drop)
		return events, false, err
	}
	if drop {
		return nil, false, nil
	}
	at := r.Decision.Request.Time
	if at.IsZero() {
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
			return nil, false, err
		}
	}
	stored, err := insertModelUsageTx(ctx, tx, runID, *u, r.Decision.Request.Path, at, types.RunEvidenceRunnerAsserted)
	return nil, stored, err
}

func (s PG) InsertModelUsage(ctx context.Context, runID uuid.UUID, u egress.ModelUsage, requestPath string, at time.Time, evidence string) (bool, error) {
	if !ValidModelUsage(u) {
		return false, fmt.Errorf("store: model usage record is not valid")
	}
	tokens, exhausts := treeCharge(u)
	var n int
	if err := s.Pool.QueryRow(ctx, insertModelUsageSQL, u.CallID, runID, at, u.Vendor, u.Host, u.Model, u.Input, u.Output,
		u.CacheRead, u.CacheWrite, u.Reasoning, u.State, u.Reason, evidence, usageURLTemplate(u, requestPath),
		tokens, exhausts).Scan(&n); err != nil {
		return false, fmt.Errorf("store: insert model usage: %w", err)
	}
	return n == 1, nil
}

// modelUsageBetweenReads runs inside a usage read's snapshot, between two of its reads (RunModelUsage's reasons
// and templates, UnitModelUsage's groups and reasons); a no-op outside a test that inserts a row there.
var modelUsageBetweenReads = func() {}

// unknownShapeTemplatesSQL is one statement's per-line url templates: the top $2 non-empty templates (count
// descending, ties by template ascending) and the rest, with any row stored without a template, as "other".
// Its sums are exactly the statement's own unknown_shape count; nothing is subtracted afterwards.
const unknownShapeTemplatesSQL = `WITH t AS (
		SELECT vendor, host, model, url_template, count(*) AS n
		FROM run_model_usage WHERE run_id=$1 AND state='uncounted' AND reason='unknown_shape'
		GROUP BY vendor, host, model, url_template),
	r AS (
		SELECT t.*, row_number() OVER (PARTITION BY vendor, host, model, (url_template = '')
		                               ORDER BY n DESC, url_template ASC) AS rk
		FROM t)
	SELECT vendor, host, model,
	       CASE WHEN url_template <> '' AND rk <= $2 THEN url_template ELSE 'other' END AS k,
	       sum(n)::bigint
	FROM r GROUP BY vendor, host, model, k
	ORDER BY vendor, host, model, k`

// RunModelUsage reads the groups, the uncounted reasons and the unknown_shape templates in one read-only
// repeatable-read snapshot, so a call stored between the reads is in none of them.
func (s PG) RunModelUsage(ctx context.Context, runID uuid.UUID) (ModelUsageSummary, error) {
	var out ModelUsageSummary
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, fmt.Errorf("store: begin model usage read: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only: nothing to undo
	rows, err := tx.Query(ctx, `SELECT u.vendor, u.host, u.model, `+usageSumsSQL+`,
			count(*), count(*) FILTER (WHERE u.state='uncounted'), count(*) FILTER (WHERE u.state='partial'), max(u.at)
		FROM run_model_usage u WHERE u.run_id=$1 GROUP BY u.vendor, u.host, u.model ORDER BY u.vendor, u.host, u.model`, runID)
	if err != nil {
		return out, fmt.Errorf("store: read model usage: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var g ModelUsageGroup
		var newest time.Time
		var over bool
		if err := rows.Scan(&g.Vendor, &g.Host, &g.Model, &g.Input, &g.Output, &g.CacheRead, &g.CacheWrite, &g.Reasoning, &over,
			&g.Calls, &g.UncountedCalls, &g.PartialCalls, &newest); err != nil {
			return out, fmt.Errorf("store: scan model usage: %w", err)
		}
		if over {
			g = g.Uncounted()
		}
		if out.UpdatedAt == nil || newest.After(*out.UpdatedAt) {
			t := newest
			out.UpdatedAt = &t
		}
		out.Groups = append(out.Groups, g)
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("store: read model usage: %w", err)
	}
	if err := foldGroupCounts(ctx, tx, &out, `SELECT vendor, host, model, reason, count(*)
		FROM run_model_usage WHERE run_id=$1 AND state='uncounted' GROUP BY vendor, host, model, reason`,
		func(g *ModelUsageGroup, key string, n int64) {
			if g.UncountedReasons == nil {
				g.UncountedReasons = map[string]int64{}
			}
			g.UncountedReasons[key] += n
		}, runID); err != nil {
		return out, fmt.Errorf("store: read model usage reasons: %w", err)
	}
	modelUsageBetweenReads()
	if err := foldGroupCounts(ctx, tx, &out, unknownShapeTemplatesSQL,
		func(g *ModelUsageGroup, key string, n int64) {
			if g.UncountedURLTemplates == nil {
				g.UncountedURLTemplates = map[string]int64{}
			}
			g.UncountedURLTemplates[key] += n
		}, runID, MaxUncountedURLTemplates); err != nil {
		return out, fmt.Errorf("store: read model usage url templates: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return out, fmt.Errorf("store: end model usage read: %w", err)
	}
	return out, nil
}

// foldGroupCounts runs a query of (vendor, host, model, key, n) rows and hands each to fold on the group of
// out it names, as the query returned it.
func foldGroupCounts(ctx context.Context, tx pgx.Tx, out *ModelUsageSummary, query string, fold func(g *ModelUsageGroup, key string, n int64), args ...any) error {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	// The loaded groups are keyed once, so each returned row is one lookup, not a scan of every group.
	type line struct{ vendor, host, model string }
	at := make(map[line]int, len(out.Groups))
	for i, g := range out.Groups {
		at[line{g.Vendor, g.Host, g.Model}] = i
	}
	for rows.Next() {
		var vendor, host, model, key string
		var n int64
		if err := rows.Scan(&vendor, &host, &model, &key, &n); err != nil {
			return err
		}
		if i, ok := at[line{vendor, host, model}]; ok {
			fold(&out.Groups[i], key, n)
		}
	}
	return rows.Err()
}

// opaqueTunnelsPerRunSQL counts one run's opaque tunnels over the audit_events rows an opaqueTunnelEventsSQL
// filter selects. Either row marks a tunnel: the allow the proxy marks model_tunnel, or the bypass row an older
// runner (or a run with content inspection on) writes. One tunnel can write both, so the larger count, not the sum.
const (
	opaqueTunnelsPerRunSQL = `GREATEST(
		count(*) FILTER (WHERE action='egress.allow' AND data->>'model_tunnel'='true'),
		count(*) FILTER (WHERE action='llm.scan.bypass'))`
	opaqueTunnelEventsSQL = `action IN ('egress.allow','llm.scan.bypass')`
)

func (s PG) RunOpaqueTunnels(ctx context.Context, runID uuid.UUID) (int64, error) {
	var n int64
	if err := s.Pool.QueryRow(ctx, `SELECT `+opaqueTunnelsPerRunSQL+`
		FROM audit_events WHERE run_id=$1 AND `+opaqueTunnelEventsSQL, runID).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count opaque tunnels: %w", err)
	}
	return n, nil
}
