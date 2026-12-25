// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Integration tests for the paginated read surface (store.*Page + the LIMIT/
// OFFSET clause). Guarded by WARDYN_TEST_PG. Run with:
//
//	WARDYN_TEST_PG=postgres://... go test ./internal/store/...
//
// The run-scoped audit-events path is the deterministic, isolated way to prove
// LIMIT/OFFSET/order end-to-end: a unique run_id means these assertions never
// depend on any other rows in the shared DB. ListRunsPage is covered for its
// bound/window contract with a marker set the test fully owns.
package store_test

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil/approvaltest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_QueryAuditEventsPage_LimitOffset proves the per-run audit page bounds at
// LIMIT, walks forward with OFFSET, stays in seq (ASC) order, and returns the
// whole trail when unbounded — the contract the /audit endpoint's ?limit=&offset=
// and X-Wardyn-Truncated disclosure depend on.
func TestPG_QueryAuditEventsPage_LimitOffset(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	runID := uuid.New()
	const n = 7
	for i := 0; i < n; i++ {
		ev := types.AuditEvent{
			ID:        uuid.New(),
			Time:      time.Now().UTC(),
			RunID:     &runID,
			ActorType: types.ActorSystem,
			Actor:     "pagination-test",
			Action:    "test.event",
			Outcome:   "success",
		}
		if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
			t.Fatalf("insert audit event %d: %v", i, err)
		}
	}
	// audit_events is append-only (no DELETE), so no cleanup — the unique runID
	// keeps every assertion below scoped to just these n rows.

	// Unbounded returns the whole trail in insertion (seq ASC) order.
	all, err := pg.QueryAuditEventsPage(ctx, runID, store.Page{})
	if err != nil {
		t.Fatalf("unbounded: %v", err)
	}
	if len(all) != n {
		t.Fatalf("unbounded len = %d, want %d", len(all), n)
	}
	for i := 1; i < len(all); i++ {
		if !all[i].Time.Before(all[i-1].Time) && all[i].ID == all[i-1].ID {
			t.Fatalf("duplicate/unordered event at %d", i)
		}
	}

	// LIMIT bounds the page.
	page1, err := pg.QueryAuditEventsPage(ctx, runID, store.Page{Limit: 3})
	if err != nil {
		t.Fatalf("limit page: %v", err)
	}
	if len(page1) != 3 {
		t.Fatalf("limit=3 len = %d, want 3", len(page1))
	}
	// First page equals the first 3 of the full ASC trail.
	for i := 0; i < 3; i++ {
		if page1[i].ID != all[i].ID {
			t.Fatalf("page1[%d].ID = %s, want %s", i, page1[i].ID, all[i].ID)
		}
	}

	// OFFSET walks forward, disjoint from page1 and still ASC.
	page2, err := pg.QueryAuditEventsPage(ctx, runID, store.Page{Limit: 3, Offset: 3})
	if err != nil {
		t.Fatalf("offset page: %v", err)
	}
	if len(page2) != 3 {
		t.Fatalf("limit=3 offset=3 len = %d, want 3", len(page2))
	}
	for i := 0; i < 3; i++ {
		if page2[i].ID != all[i+3].ID {
			t.Fatalf("page2[%d].ID = %s, want %s", i, page2[i].ID, all[i+3].ID)
		}
	}

	// The final short page (offset past all but the last event) proves OFFSET
	// reaches the newest event under ASC order — the /audit paging that lets a
	// client walk to run.complete instead of losing it to a cap.
	last, err := pg.QueryAuditEventsPage(ctx, runID, store.Page{Limit: 3, Offset: 6})
	if err != nil {
		t.Fatalf("last page: %v", err)
	}
	if len(last) != 1 || last[0].ID != all[n-1].ID {
		t.Fatalf("last page = %v, want the single newest event %s", last, all[n-1].ID)
	}
}

// TestPG_QueryAuditEventsPage_Newest proves Page.Newest answers a run's newest window newest-first on both
// per-run reads (plain and filtered), while the default stays oldest-first.
func TestPG_QueryAuditEventsPage_Newest(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	runID := uuid.New()
	var ids []uuid.UUID
	for i := 0; i < 5; i++ {
		ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), RunID: &runID, ActorType: types.ActorSystem,
			Actor: "newest-test", Action: "egress.allow", Outcome: "success"}
		if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
			t.Fatalf("insert audit event %d: %v", i, err)
		}
		ids = append(ids, ev.ID)
	}

	plain, err := pg.QueryAuditEventsPage(ctx, runID, store.Page{Limit: 2, Newest: true})
	if err != nil {
		t.Fatal(err)
	}
	filtered, err := pg.QueryAuditEventsFilteredPage(ctx, &runID, store.AuditFilter{ActionPrefix: "egress."}, store.Page{Limit: 2, Newest: true})
	if err != nil {
		t.Fatal(err)
	}
	oldest, err := pg.QueryAuditEventsPage(ctx, runID, store.Page{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{ids[4].String(), ids[3].String()}
	if got := eventIDs(plain); !reflect.DeepEqual(got, want) {
		t.Errorf("plain Newest = %v, want %v", got, want)
	}
	if got := eventIDs(filtered); !reflect.DeepEqual(got, want) {
		t.Errorf("filtered Newest = %v, want %v", got, want)
	}
	if got := eventIDs(oldest); !reflect.DeepEqual(got, []string{ids[0].String(), ids[1].String()}) {
		t.Errorf("default = %v, want the oldest two", got)
	}
}

// TestPG_ListRunsPage_BoundAndWindow proves ListRunsPage caps at LIMIT and that
// OFFSET shifts the window, using a marker set the test fully owns so the
// assertions hold regardless of other rows in the shared DB.
func TestPG_ListRunsPage_BoundAndWindow(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	marker := "pager-" + uuid.NewString()
	const n = 5
	base := time.Now().UTC()
	for i := 0; i < n; i++ {
		r := newRun(types.RunRunning)
		r.CreatedBy = marker
		// Strictly decreasing created_at so ORDER BY created_at DESC gives a
		// deterministic order among the marker rows (newest first = i==0).
		r.CreatedAt = base.Add(time.Duration(-i) * time.Second)
		r.UpdatedAt = r.CreatedAt
		persistRun(t, ctx, pool, r)
	}

	// A LIMIT smaller than the total table never returns more than LIMIT rows.
	bounded, err := pg.ListRunsPage(ctx, store.Page{Limit: 2})
	if err != nil {
		t.Fatalf("bounded: %v", err)
	}
	if len(bounded) != 2 {
		t.Fatalf("limit=2 len = %d, want 2 (>=5 rows exist)", len(bounded))
	}

	// Collect just the marker rows across the whole table; they must appear in
	// created_at DESC order (newest CreatedBy==marker first).
	all, err := pg.ListRunsPage(ctx, store.Page{})
	if err != nil {
		t.Fatalf("unbounded: %v", err)
	}
	var mine []types.AgentRun
	for _, r := range all {
		if r.CreatedBy == marker {
			mine = append(mine, r)
		}
	}
	if len(mine) != n {
		t.Fatalf("marker rows = %d, want %d", len(mine), n)
	}
	for i := 1; i < len(mine); i++ {
		if mine[i].CreatedAt.After(mine[i-1].CreatedAt) {
			t.Fatalf("marker rows not in created_at DESC order at %d", i)
		}
	}
}

// TestPG_ListApprovalsPageByRunCreator pins the JOIN predicate the API's member
// approvals queue is entirely built on.
//
// The api layer decides WHETHER to scope; this query decides WHAT scoped means,
// and approvals carry no created_by of their own — the ownership lives one table
// over, on agent_runs. So the whole member-tier guarantee ("you see approvals on
// runs you created, and no others") is one JOIN predicate, and nothing exercised
// it: the test-gaps report (`make test-gaps`) listed ListApprovalsPageByRunCreator as untested in both
// the union and the Postgres lane, and the api-side test above drives a fixture
// double rather than this SQL.
//
// Every row is marker-scoped so the assertions hold inside the shared database.
func TestPG_ListApprovalsPageByRunCreator(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	mine := "creator-" + uuid.NewString()
	theirs := "creator-" + uuid.NewString()

	seed := func(createdBy string, state types.ApprovalState, at time.Time) uuid.UUID {
		t.Helper()
		r := newRun(types.RunRunning)
		r.CreatedBy = createdBy
		persistRun(t, ctx, pool, r)
		ap := types.ApprovalRequest{
			ID: uuid.New(), RunID: r.ID, Kind: types.ApprovalEgressDomain,
			RequestedScope: []byte(`{"host":"example.com"}`),
			State:          state, RequestedAt: at,
		}
		if _, err := pg.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, ap.RunID), ap); err != nil {
			t.Fatalf("create approval: %v", err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM approvals WHERE id=$1`, ap.ID) })
		return ap.ID
	}

	base := time.Now().UTC()
	newest := seed(mine, types.ApprovalPending, base)
	older := seed(mine, types.ApprovalPending, base.Add(-time.Minute))
	decided := seed(mine, types.ApprovalApproved, base.Add(-2*time.Minute))
	foreign := seed(theirs, types.ApprovalPending, base)

	only := func(t *testing.T, got []types.ApprovalRequest) []uuid.UUID {
		t.Helper()
		var ids []uuid.UUID
		for _, ap := range got {
			switch ap.ID {
			case newest, older, decided, foreign:
				ids = append(ids, ap.ID)
			}
		}
		return ids
	}

	// The JOIN: this creator's rows, and NOT the other creator's, in
	// requested_at DESC order.
	got, err := pg.ListApprovalsPageByRunCreator(ctx, mine, "", store.Page{})
	if err != nil {
		t.Fatalf("unfiltered: %v", err)
	}
	ids := only(t, got)
	want := []uuid.UUID{newest, older, decided}
	if len(ids) != len(want) {
		t.Fatalf("got %v, want exactly %v — the JOIN either dropped an owned row or admitted a foreign one", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("order = %v, want requested_at DESC %v", ids, want)
		}
	}
	// Stated separately from the count so a failure names the security half.
	for _, id := range ids {
		if id == foreign {
			t.Errorf("approval %s on ANOTHER creator's run was returned", foreign)
		}
	}

	// The state filter composes with the JOIN rather than replacing it.
	pending, err := pg.ListApprovalsPageByRunCreator(ctx, mine, types.ApprovalPending, store.Page{})
	if err != nil {
		t.Fatalf("state-filtered: %v", err)
	}
	if ids := only(t, pending); len(ids) != 2 || ids[0] != newest || ids[1] != older {
		t.Errorf("state=PENDING gave %v, want [%s %s]", ids, newest, older)
	}

	// LIMIT/OFFSET window the SCOPED set, not the table.
	first, err := pg.ListApprovalsPageByRunCreator(ctx, mine, "", store.Page{Limit: 1})
	if err != nil {
		t.Fatalf("limit: %v", err)
	}
	if len(first) != 1 || first[0].ID != newest {
		t.Errorf("limit=1 gave %+v, want just the newest owned row %s", only(t, first), newest)
	}
	second, err := pg.ListApprovalsPageByRunCreator(ctx, mine, "", store.Page{Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("offset: %v", err)
	}
	if len(second) != 1 || second[0].ID != older {
		t.Errorf("limit=1 offset=1 gave %+v, want the second owned row %s", only(t, second), older)
	}

	// A creator with no runs gets nothing — not "everything".
	none, err := pg.ListApprovalsPageByRunCreator(ctx, "creator-"+uuid.NewString(), "", store.Page{})
	if err != nil {
		t.Fatalf("unknown creator: %v", err)
	}
	if ids := only(t, none); len(ids) != 0 {
		t.Errorf("an unknown creator was served %v, want none", ids)
	}
}

// TestPG_ListApprovalsPageByRun pins the SQL behind the ?run_id= list:
// the WHERE runs at the DB, the state filter composes with it rather than
// replacing it, and LIMIT/OFFSET window the RUN's set. Before this method
// existed, that request went through ListApprovals -> Page{} -> no LIMIT clause
// at all, so a run's detail page read the whole approvals table on every poll.
//
// Every row is marker-scoped (a fresh run id) so the assertions hold inside the
// shared database.
func TestPG_ListApprovalsPageByRun(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	// Each row gets a DISTINCT scope: approvals_pending_noncred_uniq (0022)
	// refuses two PENDING rows with the same (run, kind, scope).
	seed := func(runID uuid.UUID, state types.ApprovalState, host string, at time.Time) uuid.UUID {
		t.Helper()
		ap := types.ApprovalRequest{
			ID: uuid.New(), RunID: runID, Kind: types.ApprovalEgressDomain,
			RequestedScope: []byte(`{"host":"` + host + `"}`),
			State:          state, RequestedAt: at,
		}
		if _, err := pg.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, ap.RunID), ap); err != nil {
			t.Fatalf("create approval: %v", err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM approvals WHERE id=$1`, ap.ID) })
		return ap.ID
	}

	mine, other := uuid.New(), uuid.New()
	r := newRun(types.RunRunning)
	r.ID = mine
	persistRun(t, ctx, pool, r)
	r2 := newRun(types.RunRunning)
	r2.ID = other
	persistRun(t, ctx, pool, r2)

	base := time.Now().UTC()
	newest := seed(mine, types.ApprovalPending, "a.example.com", base)
	older := seed(mine, types.ApprovalPending, "b.example.com", base.Add(-time.Minute))
	decided := seed(mine, types.ApprovalApproved, "c.example.com", base.Add(-2*time.Minute))
	foreign := seed(other, types.ApprovalPending, "d.example.com", base)

	ids := func(got []types.ApprovalRequest) []uuid.UUID {
		out := make([]uuid.UUID, 0, len(got))
		for _, ap := range got {
			out = append(out, ap.ID)
		}
		return out
	}

	got, err := pg.ListApprovalsPageByRun(ctx, mine, "", store.Page{})
	if err != nil {
		t.Fatalf("unfiltered: %v", err)
	}
	want := []uuid.UUID{newest, older, decided}
	if g := ids(got); len(g) != len(want) || g[0] != want[0] || g[1] != want[1] || g[2] != want[2] {
		t.Fatalf("got %v, want exactly this run's rows in requested_at DESC order %v", g, want)
	}
	for _, id := range ids(got) {
		if id == foreign {
			t.Errorf("another run's approval %s was returned", foreign)
		}
	}

	pending, err := pg.ListApprovalsPageByRun(ctx, mine, types.ApprovalPending, store.Page{})
	if err != nil {
		t.Fatalf("state-filtered: %v", err)
	}
	if g := ids(pending); len(g) != 2 || g[0] != newest || g[1] != older {
		t.Errorf("state=PENDING gave %v, want [%s %s]", g, newest, older)
	}

	first, err := pg.ListApprovalsPageByRun(ctx, mine, "", store.Page{Limit: 1})
	if err != nil {
		t.Fatalf("limit: %v", err)
	}
	if len(first) != 1 || first[0].ID != newest {
		t.Errorf("limit=1 gave %v, want just %s", ids(first), newest)
	}
	second, err := pg.ListApprovalsPageByRun(ctx, mine, "", store.Page{Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("offset: %v", err)
	}
	if len(second) != 1 || second[0].ID != older {
		t.Errorf("limit=1 offset=1 gave %v, want %s", ids(second), older)
	}

	none, err := pg.ListApprovalsPageByRun(ctx, uuid.New(), "", store.Page{})
	if err != nil {
		t.Fatalf("unknown run: %v", err)
	}
	if len(none) != 0 {
		t.Errorf("an unknown run was served %v, want none", ids(none))
	}
}

// TestPG_ListApprovalsPageByRunCreatorReadsTheWholeApprovalRow is the pin for
// the member's unscoped GET /approvals is the ONE approvals reader that
// hand-wrote its thirteen columns instead of splicing approvalCols, the const
// every other reader shares. scanApproval is shared, so the next column appended
// to approvalCols — the documented way to add one, "APPENDED to the const and to
// the end of this Scan" — lands in every admin path and NOT here: the member's
// queue 500s on scan arity while every gate stays green, which is exactly the
// shape a column-list copy fails in.
//
// Asserted as "the same ROW, field for field, from both readers" rather than by
// inspecting SQL text: the drift is only ever observable as a column the two
// lists disagree about, and a decided row is seeded precisely so the two
// decision columns (which a raise never sets) are non-zero and a transposition
// or an omission has something to show.
func TestPG_ListApprovalsPageByRunCreatorReadsTheWholeApprovalRow(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	creator := "creator-" + uuid.NewString()
	r := newRun(types.RunRunning)
	r.CreatedBy = creator
	persistRun(t, ctx, pool, r)

	ap := types.ApprovalRequest{
		ID: uuid.New(), RunID: r.ID, Kind: types.ApprovalEgressDomain,
		RequestedScope: []byte(`{"host":"example.com"}`),
		State:          types.ApprovalPending, RequestedAt: time.Now().UTC(),
	}
	if _, err := pg.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, ap.RunID), ap); err != nil {
		t.Fatalf("create approval: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM approvals WHERE id=$1`, ap.ID) })
	// DECIDED, with a scope and an expiry: the two columns approvalCols carries
	// and approvalInsertCols does not are the ones a copied list forgets.
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	if _, err := pg.DecideApproval(ctx, ap.ID, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: creator, Reason: "b8-f7",
		Scope: types.ScopeAlways, ExpiresAt: &expires,
	}); err != nil {
		t.Fatalf("decide approval: %v", err)
	}

	find := func(t *testing.T, rows []types.ApprovalRequest) types.ApprovalRequest {
		t.Helper()
		for _, got := range rows {
			if got.ID == ap.ID {
				return got
			}
		}
		t.Fatalf("the seeded approval %s was not returned at all", ap.ID)
		return types.ApprovalRequest{}
	}

	page, err := pg.ListApprovalsPage(ctx, "", store.Page{})
	if err != nil {
		t.Fatalf("ListApprovalsPage (the admin reader, which splices approvalCols): %v", err)
	}
	creatorPage, err := pg.ListApprovalsPageByRunCreator(ctx, creator, "", store.Page{})
	if err != nil {
		t.Fatalf("ListApprovalsPageByRunCreator: %v — a scan error here IS the finding: the member's unscoped "+
			"GET /approvals reads a column list of its own, so a column appended to approvalCols leaves this "+
			"reader's Scan short while every admin path stays green", err)
	}
	want, got := find(t, page), find(t, creatorPage)
	if !reflect.DeepEqual(want, got) {
		t.Errorf("the creator-scoped reader returned a DIFFERENT row than the shared page reader.\n got  = %+v\n want = %+v\n"+
			"Both scan through scanApproval, so any difference is the hand-written column list disagreeing with "+
			"approvalCols — the member's queue serving something other than the row every admin path serves", got, want)
	}
}

// Rows that share a timestamp still have one order, so offset pages neither repeat nor skip one.
func TestPG_OffsetPages_BreakTimeTiesByID(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := t.Context()
	pg := store.NewPG(pool)
	at := time.Now().UTC().Truncate(time.Microsecond)
	const n = 6
	creator := "tie-" + uuid.NewString()
	var runs, approvals []string
	var one uuid.UUID
	for i := range n {
		r := newRun(types.RunRunning)
		r.CreatedBy, r.CreatedAt, r.UpdatedAt = creator, at, at
		persistRun(t, ctx, pool, r)
		runs = append(runs, r.ID.String())
		if i == 0 {
			one = r.ID
		}
		ap := types.ApprovalRequest{ID: uuid.New(), RunID: one, Kind: types.ApprovalEgressDomain,
			RequestedScope: []byte(`{"host":"` + r.ID.String() + `.example.com"}`), State: types.ApprovalPending, RequestedAt: at}
		if _, err := pg.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, ap.RunID), ap); err != nil {
			t.Fatalf("create approval: %v", err)
		}
		approvals = append(approvals, ap.ID.String())
	}
	// Each insert moves the run's time by its own reading of the clocks, so the tie is made afterwards.
	if tag, err := pool.Exec(ctx, `UPDATE agent_runs SET created_at=$1 WHERE created_by=$2`, at, creator); err != nil || tag.RowsAffected() != n {
		t.Fatalf("give the runs one time: %d rows, %v; want %d", tag.RowsAffected(), err, n)
	}
	descending := func(ids []string) []string {
		slices.Sort(ids)
		slices.Reverse(ids)
		return ids
	}
	walk := func(name string, want []string, page func(store.Page) ([]string, error)) {
		t.Helper()
		var got []string
		for i := range n {
			ids, err := page(store.Page{Limit: 1, Offset: i})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got = append(got, ids...)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s pages = %v, want id descending %v", name, got, want)
		}
	}
	apIDs := func(got []types.ApprovalRequest, err error) ([]string, error) {
		var ids []string
		for _, a := range got {
			ids = append(ids, a.ID.String())
		}
		return ids, err
	}
	descending(runs)
	descending(approvals)
	walk("runs", runs, func(p store.Page) ([]string, error) {
		got, err := pg.ListRunsPage(ctx, p)
		var ids []string
		for _, r := range got {
			ids = append(ids, r.ID.String())
		}
		return ids, err
	})
	walk("approvals", approvals, func(p store.Page) ([]string, error) { return apIDs(pg.ListApprovalsPage(ctx, "", p)) })
	walk("approvals by creator", approvals, func(p store.Page) ([]string, error) {
		return apIDs(pg.ListApprovalsPageByRunCreator(ctx, creator, "", p))
	})
	walk("approvals by run", approvals, func(p store.Page) ([]string, error) {
		return apIDs(pg.ListApprovalsPageByRun(ctx, one, "", p))
	})
}
