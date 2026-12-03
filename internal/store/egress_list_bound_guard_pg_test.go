// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

// Live test of the database guard on a knob a list source keeps (migration 0450_egress_list_source_writes).
// Guarded by WARDYN_TEST_PG like every *_pg_test.go here; the test migrates a throwaway database.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_ListBoundKnobGuard: a write that changes a knob a list source keeps is refused unless the list's commit
// marked its transaction. An older release writes a unit and the boundary with the same statements as the store's
// unit upsert and boundary put, so those stand in for it, beside plain UPDATEs. On a standalone unit, a composed
// unit and the boundary: a changed or dropped bound knob, and the reasons of a bound allowed_domains, are refused;
// the same entries in another order, a knob no source keeps, the limits, the name, a move of the knob to the
// ceiling with its entries kept, and the stamps' own writes pass. The marked transaction changes the bound knob and
// the mark ends with it; once the stamp is cleared the knob is editable again. Fails on a schema without the guard
// at "an older release's unit upsert".
func TestPG_ListBoundKnobGuard(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	stamp := types.ListStamp{SourceID: uuid.New(), Source: "corp-allow", Revision: "r1"}
	refused := func(what string, err error) {
		t.Helper()
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "23514" || pe.ConstraintName != "egress_list_bound_knob" {
			t.Fatalf("%s = %v, want the bound-knob refusal", what, err)
		}
	}
	passed := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	upsert := func(u types.GovernanceUnit) error {
		_, err := st.UpsertGovernanceUnit(ctx, u)
		return err
	}
	exec := func(sql string, args ...any) error {
		_, err := pool.Exec(ctx, sql, args...)
		return err
	}

	// A standalone unit whose allowed_domains a source keeps. The stamp write is not marked: it changes no knob.
	u := newGovernanceUnit("ls-guard-u")
	u.Ceiling.AllowedDomains = []string{"a.example", "b.example"}
	u.DomainReasons = map[string]string{"a.example": "the mirror"}
	u, err := st.UpsertGovernanceUnit(ctx, u)
	passed("seed the unit", err)
	t.Cleanup(func() { _ = st.DeleteGovernanceUnit(ctx, u.ID) })
	unitTarget := types.ListTarget{Kind: types.ListTargetUnit, UnitID: &u.ID}
	passed("an unmarked stamp write", store.SetListStampQ(ctx, pool, unitTarget, "allowed_domains", stamp))

	drift := u
	drift.Ceiling.AllowedDomains = []string{"z.example"}
	refused("an older release's unit upsert changing the bound list", upsert(drift))
	refused("a plain UPDATE of the bound list",
		exec(`UPDATE governance_units SET ceiling = jsonb_set(ceiling, '{allowed_domains}', '["z.example"]') WHERE id = $1`, u.ID))
	refused("a plain UPDATE dropping the bound list", exec(`UPDATE governance_units SET ceiling = ceiling - 'allowed_domains' WHERE id = $1`, u.ID))
	refused("a plain UPDATE of the reasons of a bound allowed_domains", exec(`UPDATE governance_units SET domain_reasons = '{}' WHERE id = $1`, u.ID))

	kept := u
	kept.Name = "ls-guard-u2"
	kept.Ceiling.AllowedDomains = []string{"b.example", "a.example"}
	kept.Ceiling.DeniedDomains = []string{"bad.example"}
	kept.Limits.DenyInteractive = false
	passed("a write that keeps the bound entries, in another order, and changes what no source keeps", upsert(kept))
	if got, _ := store.GetGovernanceUnitQ(ctx, pool, u.ID, false); got.Name != "ls-guard-u2" || len(got.Ceiling.DeniedDomains) != 1 {
		t.Fatalf("after the write: %+v, want the new name and denied list", got)
	}

	// The list's commit: a marked transaction changes the bound knob, and the mark ends with it.
	conn, err := pool.Acquire(ctx)
	passed("acquire a connection", err)
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	passed("begin", err)
	passed("mark the list write", store.MarkListWriteQ(ctx, tx))
	listed := kept
	listed.Ceiling.AllowedDomains = []string{"c.example"}
	listed.DomainReasons = map[string]string{"c.example": "the new mirror"}
	_, err = store.WriteGovernanceUnitQ(ctx, tx, u.ID, func([]types.GovernanceUnit, []types.GovernanceMembership) (types.GovernanceUnit, error) {
		return listed, nil
	})
	passed("the marked write", err)
	passed("commit", tx.Commit(ctx))
	_, err = conn.Exec(ctx, `UPDATE governance_units SET ceiling = jsonb_set(ceiling, '{allowed_domains}', '["z.example"]') WHERE id = $1`, u.ID)
	refused("an unmarked write on the same connection after the marked commit", err)
	conn.Release() // the writes below take their own connections; the deferred Release is then a no-op

	// A composed unit: its overlay keeps the knob, so an overlay that leaves it out takes it away; a move to a
	// standalone row that keeps the entries in its ceiling keeps it.
	parent := seedGovernanceUnit(t, st, "ls-guard-parent")
	child, err := st.UpsertGovernanceUnit(ctx, types.GovernanceUnit{
		Name: "ls-guard-child", CreatedBy: "seed", ParentID: &parent.ID, Overlay: &types.CeilingOverlay{AllowedDomains: &[]string{"pypi.org"}},
	})
	passed("seed the composed unit", err)
	t.Cleanup(func() { _ = st.DeleteGovernanceUnit(ctx, child.ID) })
	passed("stamp the composed unit", store.SetListStampQ(ctx, pool, types.ListTarget{Kind: types.ListTargetUnit, UnitID: &child.ID}, "allowed_domains", stamp))
	gone := child
	gone.Overlay = &types.CeilingOverlay{}
	refused("an overlay that leaves the bound knob out", upsert(gone))
	moved := types.GovernanceUnit{ID: child.ID, Name: child.Name, CreatedBy: "seed", Ceiling: types.RunPolicySpec{AllowedDomains: []string{"pypi.org"}}}
	passed("a move to a standalone row with the same entries", upsert(moved))

	// The boundary, its denied_domains bound: a put dropping it is refused; one that keeps it and changes the mode
	// and the reasons, which a bound denied_domains does not keep, passes.
	denied := []string{"x.example"}
	_, err = store.PutBoundaryQ(ctx, pool, types.BoundaryWrite{Mode: types.BoundaryNoLimits, Spec: types.BoundarySpec{DeniedDomains: &denied}}, "ann")
	passed("seed the boundary", err)
	boundary := types.ListTarget{Kind: types.ListTargetBoundary}
	passed("stamp the boundary", store.SetListStampQ(ctx, pool, boundary, "denied_domains", stamp))
	_, err = store.PutBoundaryQ(ctx, pool, types.BoundaryWrite{Mode: types.BoundaryNoLimits}, "old")
	refused("an older release's boundary put dropping the bound denied list", err)
	reasons := map[string]string{"*.example.org": "every docs host"}
	_, err = store.PutBoundaryQ(ctx, pool, types.BoundaryWrite{Mode: types.BoundaryHardLimits, Spec: types.BoundarySpec{DeniedDomains: &denied}, DomainReasons: &reasons}, "old")
	passed("a boundary put that keeps the bound denied list", err)

	// Unbound: the stamp's clear is not marked either, and the knob is then editable by hand.
	cleared, err := store.ClearListStampQ(ctx, pool, boundary, "denied_domains", stamp.SourceID)
	if err != nil || !cleared {
		t.Fatalf("clear the boundary stamp = %v, %v", cleared, err)
	}
	_, err = store.PutBoundaryQ(ctx, pool, types.BoundaryWrite{Mode: types.BoundaryNoLimits}, "ann")
	passed("a boundary put after the unbind", err)
}
