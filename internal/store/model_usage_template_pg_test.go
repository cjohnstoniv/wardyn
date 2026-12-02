// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for run_model_usage.url_template: what is stored on each door, and the bounded,
// snapshot-consistent read of a model line's unknown_shape templates. Guarded by WARDYN_TEST_PG.
package store_test

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

const templateHost = "gw.corp.example"

// seedTemplateRows writes n unknown_shape rows of one model line straight into the table, as a row before the
// column existed would read (template "") or as an earlier read of the control plane stored it.
func seedTemplateRows(t *testing.T, pool *pgxpool.Pool, run uuid.UUID, template string, n int) {
	t.Helper()
	for range n {
		if _, err := pool.Exec(context.Background(), `INSERT INTO run_model_usage
			(call_id, run_id, at, vendor, host, model, state, reason, url_template)
			VALUES ($1,$2,now(),'anthropic',$3,'m','uncounted','unknown_shape',$4)`, uuid.New(), run, templateHost, template); err != nil {
			t.Fatal(err)
		}
	}
}

func storedTemplates(t *testing.T, pool *pgxpool.Pool, run uuid.UUID) map[string]int {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT url_template, count(*) FROM run_model_usage WHERE run_id=$1 GROUP BY url_template`, run)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			t.Fatal(err)
		}
		out[k] = n
	}
	return out
}

// Only an unknown_shape row stores a path, and only as a url.template: a raw path (an older or a forged proxy)
// is templated on arrival, on the direct post and on the runner's replay alike.
func TestPG_ModelUsageStoresOnlyTheTemplate(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	unknown := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: templateHost, State: "uncounted", Reason: "unknown_shape"}
	if _, err := st.InsertModelUsage(ctx, run.ID, unknown, "/t/sk-ant-api03-abc/infer?k=v", time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	counted := usageCall(templateHost, "m", 1, 1)
	if _, err := st.InsertModelUsage(ctx, run.ID, counted, "/wardyn/llm/anthropic/v1/messages", time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	replayed := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: templateHost, State: "uncounted", Reason: "unknown_shape"}
	row.Decision.RuleSource = "llm:usage"
	row.Decision.Usage = &replayed
	row.Decision.Request.Path = "/wardyn/llm/anthropic/prod-key-abc/infer?x=1"
	row.Decision.Request.Time = time.Now().UTC().Truncate(time.Microsecond)
	row = rehashSpoolRow(t, row)
	if first, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || !first {
		t.Fatalf("replay: %v %v", first, err)
	}
	want := map[string]int{"/{id}/{id}/infer": 1, "": 1, "/wardyn/llm/anthropic/{id}/infer": 1}
	if got := storedTemplates(t, pool, run.ID); !maps.Equal(got, want) {
		t.Fatalf("stored templates %v, want %v", got, want)
	}
}

// A counted or partial row that names unknown_shape contradicts the pair the proxy writes: it is stored as sent
// with no template, on the direct post and on the runner's replay, never refused, and the ordinary uncounted
// unknown_shape row beside it keeps its template. The read counts the unknown_shape row only.
func TestPG_ModelUsageTemplateNeedsTheUncountedStateAndReason(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	for _, state := range []string{"counted", "partial"} {
		u := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: templateHost, Model: "m", State: state, Reason: "unknown_shape", Input: 1}
		if _, err := st.InsertModelUsage(ctx, run.ID, u, "/wardyn/llm/anthropic/prod-key-abc/infer", time.Now(), ""); err != nil {
			t.Fatalf("direct %s: %v", state, err)
		}
	}
	replayed := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: templateHost, Model: "m", State: "counted", Reason: "unknown_shape", Input: 1}
	row.Decision.RuleSource = "llm:usage"
	row.Decision.Usage = &replayed
	row.Decision.Request.Path = "/wardyn/llm/anthropic/prod-key-abc/infer"
	row.Decision.Request.Time = time.Now().UTC().Truncate(time.Microsecond)
	row = rehashSpoolRow(t, row)
	if first, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || !first {
		t.Fatalf("replay: %v %v", first, err)
	}
	control := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", Host: templateHost, Model: "m", State: "uncounted", Reason: "unknown_shape"}
	if _, err := st.InsertModelUsage(ctx, run.ID, control, "/wardyn/llm/anthropic/prod-key-abc/infer", time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	if got, want := storedTemplates(t, pool, run.ID), map[string]int{"": 3, "/wardyn/llm/anthropic/{id}/infer": 1}; !maps.Equal(got, want) {
		t.Fatalf("stored templates %v, want %v", got, want)
	}
	sum, err := st.RunModelUsage(ctx, run.ID)
	if err != nil || len(sum.Groups) != 1 {
		t.Fatalf("summary %+v %v", sum, err)
	}
	if got, want := sum.Groups[0].UncountedURLTemplates, map[string]int64{"/wardyn/llm/anthropic/{id}/infer": 1}; !maps.Equal(got, want) {
		t.Fatalf("templates %v, want %v", got, want)
	}
}

// Each model line of one run gets only its own reasons and templates, however many lines there are.
func TestPG_RunModelUsageLinesStayIsolated(t *testing.T) {
	pool, st, _, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	for i := range 30 {
		for j := 0; j <= i%3; j++ {
			if _, err := pool.Exec(ctx, `INSERT INTO run_model_usage
				(call_id, run_id, at, vendor, host, model, state, reason, url_template)
				VALUES ($1,$2,now(),'anthropic',$3,$4,'uncounted','unknown_shape',$5)`,
				uuid.New(), run.ID, templateHost, fmt.Sprintf("m-%02d", i), fmt.Sprintf("/t%02d/{id}", i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	sum, err := st.RunModelUsage(ctx, run.ID)
	if err != nil || len(sum.Groups) != 30 {
		t.Fatalf("summary %d groups, %v", len(sum.Groups), err)
	}
	for i, g := range sum.Groups {
		n := int64(i%3 + 1)
		wantT := map[string]int64{fmt.Sprintf("/t%02d/{id}", i): n}
		if g.Model != fmt.Sprintf("m-%02d", i) || !maps.Equal(g.UncountedURLTemplates, wantT) || g.UncountedReasons["unknown_shape"] != n {
			t.Fatalf("line %s: templates %v reasons %v, want %v and %d", g.Model, g.UncountedURLTemplates, g.UncountedReasons, wantT, n)
		}
	}
}

// A model line returns its 20 most called templates, ties by template ascending, and the rest as "other"; the
// map sums to the line's unknown_shape count.
func TestPG_RunModelUsageTemplatesBounded(t *testing.T) {
	pool, st, _, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	counts := make([]int, 0, 25)
	for c := 25; c >= 7; c-- {
		counts = append(counts, c)
	}
	counts = append(counts, 6, 6, 4, 3, 2, 1) // the 20th and 21st tie at the cut
	total := 0
	for i, c := range counts {
		name := fmt.Sprintf("/t/%02d", i)
		if i == 19 {
			name = "/t/zz" // sorts after its tie, so the tie loses the last place
		}
		if i == 20 {
			name = "/t/aa"
		}
		seedTemplateRows(t, pool, run.ID, name, c)
		total += c
	}
	read := func() store.ModelUsageGroup {
		sum, err := st.RunModelUsage(ctx, run.ID)
		if err != nil || len(sum.Groups) != 1 {
			t.Fatalf("summary %+v %v", sum, err)
		}
		return sum.Groups[0]
	}
	g := read()
	if len(g.UncountedURLTemplates) != store.MaxUncountedURLTemplates+1 {
		t.Fatalf("%d keys, want 20 templates and other: %v", len(g.UncountedURLTemplates), g.UncountedURLTemplates)
	}
	if _, kept := g.UncountedURLTemplates["/t/zz"]; kept {
		t.Error("the later of two tied templates kept the last place")
	}
	if g.UncountedURLTemplates["/t/aa"] != 6 {
		t.Errorf("the earlier tied template = %d, want 6", g.UncountedURLTemplates["/t/aa"])
	}
	if want := int64(6 + 4 + 3 + 2 + 1); g.UncountedURLTemplates["other"] != want {
		t.Errorf("other = %d, want %d", g.UncountedURLTemplates["other"], want)
	}
	var sum int64
	for _, n := range g.UncountedURLTemplates {
		sum += n
	}
	if sum != g.UncountedReasons["unknown_shape"] || sum != int64(total) {
		t.Errorf("templates sum %d, unknown_shape %d, rows %d", sum, g.UncountedReasons["unknown_shape"], total)
	}
	if again := read(); !maps.Equal(again.UncountedURLTemplates, g.UncountedURLTemplates) {
		t.Errorf("a second read differs: %v", again.UncountedURLTemplates)
	}
}

// With 20 templates or fewer there is no "other"; rows stored with no template (before the column) fold into it.
func TestPG_RunModelUsageEmptyTemplateRowsFoldIntoOther(t *testing.T) {
	pool, st, _, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	seedTemplateRows(t, pool, run.ID, "/a/{id}", 1)
	seedTemplateRows(t, pool, run.ID, "/b/{id}", 1)
	sum, err := st.RunModelUsage(ctx, run.ID)
	if err != nil || len(sum.Groups) != 1 {
		t.Fatalf("summary %+v %v", sum, err)
	}
	if _, has := sum.Groups[0].UncountedURLTemplates["other"]; has || len(sum.Groups[0].UncountedURLTemplates) != 2 {
		t.Fatalf("with two templates: %v", sum.Groups[0].UncountedURLTemplates)
	}
	seedTemplateRows(t, pool, run.ID, "", 3)
	sum, err = st.RunModelUsage(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"/a/{id}": 1, "/b/{id}": 1, "other": 3}
	if got := sum.Groups[0].UncountedURLTemplates; !maps.Equal(got, want) || sum.Groups[0].UncountedReasons["unknown_shape"] != 5 {
		t.Fatalf("templates %v, unknown_shape %d; want %v and 5", got, sum.Groups[0].UncountedReasons["unknown_shape"], want)
	}
}

// RunModelUsage's three reads share one snapshot: rows committed between them (a new template that would enter
// the top 20, and a row with no template) are in none of the first read's figures and all of the second's.
func TestPG_RunModelUsageConcurrentInsertKeepsOneSnapshot(t *testing.T) {
	pool, st, _, run, _ := spoolPGFixture(t)
	ctx := context.Background()
	for i := range 20 {
		seedTemplateRows(t, pool, run.ID, fmt.Sprintf("/t/%02d", i), 2)
	}
	// The concurrent inserts go through a pool of their own: the read's transaction holds a connection of
	// pool, and a second acquire from it while it does is what WARDYN_TEST_POOL_GUARD refuses.
	writer, err := pgxpool.New(ctx, pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	restore := store.SetModelUsageBetweenReads(func() {
		seedTemplateRows(t, writer, run.ID, "/wardyn/llm/anthropic/{id}/predict", 3) // its own connection, committed
		seedTemplateRows(t, writer, run.ID, "", 1)
	})
	first, err := st.RunModelUsage(ctx, run.ID)
	restore()
	if err != nil || len(first.Groups) != 1 {
		t.Fatalf("first read %+v %v", first, err)
	}
	g := first.Groups[0]
	var sum int64
	for _, n := range g.UncountedURLTemplates {
		sum += n
	}
	_, hasNew := g.UncountedURLTemplates["/wardyn/llm/anthropic/{id}/predict"]
	_, hasOther := g.UncountedURLTemplates["other"]
	if g.Calls != 40 || g.UncountedReasons["unknown_shape"] != 40 || len(g.UncountedURLTemplates) != 20 || hasNew || hasOther || sum != 40 {
		t.Fatalf("first read: calls %d, unknown_shape %d, templates %v (sum %d)", g.Calls, g.UncountedReasons["unknown_shape"], g.UncountedURLTemplates, sum)
	}
	second, err := st.RunModelUsage(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	g = second.Groups[0]
	sum = 0
	for _, n := range g.UncountedURLTemplates {
		sum += n
	}
	if g.UncountedReasons["unknown_shape"] != 44 || g.UncountedURLTemplates["/wardyn/llm/anthropic/{id}/predict"] != 3 ||
		len(g.UncountedURLTemplates) != 21 || g.UncountedURLTemplates["other"] != 3 || sum != 44 {
		t.Fatalf("second read: unknown_shape %d, templates %v (sum %d)", g.UncountedReasons["unknown_shape"], g.UncountedURLTemplates, sum)
	}
}
