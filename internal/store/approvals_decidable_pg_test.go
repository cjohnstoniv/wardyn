// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil/approvaltest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_ListPendingDecidableCandidates pins the query behind GET /approvals?decidable_by=me: only PENDING rows,
// the caller's scope (runs they created, or launched in one of the units), the run predicate, and a keyset page
// that walks every row once in requested_at newest first, then id ascending.
func TestPG_ListPendingDecidableCandidates(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	me := "creator-" + uuid.NewString()
	u1, u2 := uuid.New(), uuid.New()
	persistUnitRows(t, ctx, pool, u1, u2)
	run := func(createdBy string, unit *uuid.UUID) uuid.UUID {
		r := newRun(types.RunRunning)
		r.CreatedBy, r.UnitID = createdBy, unit
		return persistRun(t, ctx, pool, r).ID
	}
	mine, inUnit, otherUnit, foreign := run(me, nil), run("someone-else", &u1), run("someone-else", &u2), run("someone-else", nil)

	base := time.Now().UTC().Truncate(time.Millisecond)
	seed := func(runID uuid.UUID, state types.ApprovalState, at time.Time) uuid.UUID {
		t.Helper()
		ap := types.ApprovalRequest{ID: uuid.New(), RunID: runID, Kind: types.ApprovalEgressDomain,
			RequestedScope: []byte(`{"host":"example.com"}`), State: state, RequestedAt: at}
		if _, err := pg.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, runID), ap); err != nil {
			t.Fatalf("create approval: %v", err)
		}
		return ap.ID
	}
	// Two rows share an instant, so the page order falls to the id.
	a1 := seed(mine, types.ApprovalPending, base)
	a2 := seed(inUnit, types.ApprovalPending, base)
	a3 := seed(otherUnit, types.ApprovalPending, base.Add(-time.Minute))
	a4 := seed(foreign, types.ApprovalPending, base.Add(-2*time.Minute))
	seed(mine, types.ApprovalApproved, base.Add(-3*time.Minute)) // decided: never a candidate

	ids := func(rows []store.DecidableCandidate) []uuid.UUID {
		out := make([]uuid.UUID, len(rows))
		for i, ap := range rows {
			out[i] = ap.ID
		}
		return out
	}
	read := func(q store.DecidableCandidateQuery) []uuid.UUID {
		t.Helper()
		if q.Limit == 0 {
			q.Limit = 100
		}
		rows, err := pg.ListPendingDecidableCandidates(ctx, q)
		if err != nil {
			t.Fatalf("list %+v: %v", q, err)
		}
		return ids(rows)
	}
	sameSet := func(name string, got []uuid.UUID, want ...uuid.UUID) {
		t.Helper()
		slices.SortFunc(got, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}

	all := read(store.DecidableCandidateQuery{})
	sameSet("every run", slices.Clone(all), a1, a2, a3, a4)
	sameSet("the caller's runs and one unit", read(store.DecidableCandidateQuery{Scoped: true, Creator: me, Units: []uuid.UUID{u1}}), a1, a2)
	sameSet("the caller's runs alone", read(store.DecidableCandidateQuery{Scoped: true, Creator: me}), a1)
	sameSet("two units", read(store.DecidableCandidateQuery{Scoped: true, Creator: "nobody", Units: []uuid.UUID{u1, u2}}), a2, a3)
	sameSet("one run", read(store.DecidableCandidateQuery{RunID: foreign}), a4)
	sameSet("one run outside the scope", read(store.DecidableCandidateQuery{Scoped: true, Creator: me, RunID: foreign}))

	// Newest first, the id ascending to break the tie (the order the unpaged read cuts in), and a page boundary
	// neither repeats nor skips a row. The tie is at the head, so a limit of one cuts it at an exact id.
	lo, hi := a1, a2
	if lo.String() > hi.String() {
		lo, hi = hi, lo
	}
	if want := []uuid.UUID{lo, hi, a3, a4}; !slices.Equal(all, want) {
		t.Errorf("order = %v, want %v", all, want)
	}
	if one := read(store.DecidableCandidateQuery{Limit: 1}); !slices.Equal(one, []uuid.UUID{lo}) {
		t.Errorf("a limit of one over the tie = %v, want the lower id %v", one, lo)
	}
	mineOf := func(q store.DecidableCandidateQuery) map[uuid.UUID]bool {
		rows, err := pg.ListPendingDecidableCandidates(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		out := map[uuid.UUID]bool{}
		for _, c := range rows {
			out[c.ID] = c.Mine
		}
		return out
	}
	if m := mineOf(store.DecidableCandidateQuery{Scoped: true, Creator: me, Units: []uuid.UUID{u1}, Limit: 10}); !m[a1] || m[a2] || len(m) != 2 {
		t.Errorf("Mine = %v, want true for %v (the caller's run) and false for %v (a unit's)", m, a1, a2)
	}
	var walked []uuid.UUID
	q := store.DecidableCandidateQuery{Limit: 1}
	for range 6 {
		rows, err := pg.ListPendingDecidableCandidates(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			break
		}
		walked = append(walked, rows[0].ID)
		q.After = &store.DecidableCursor{RequestedAt: rows[0].RequestedAt, ID: rows[0].ID}
	}
	if !slices.Equal(walked, all) {
		t.Errorf("walking one row at a time = %v, want %v", walked, all)
	}
}
