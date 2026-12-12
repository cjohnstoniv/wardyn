// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

// Live tests for the egress list sources, their credential versions and the list stamps (migration 0449).
// Guarded by WARDYN_TEST_PG like every *_pg_test.go here; each test migrates a throwaway database.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func listSourceFixture(name, knob string, bindings ...types.EgressListBinding) types.EgressListSource {
	now := time.Now().UTC().Truncate(time.Microsecond)
	return types.EgressListSource{
		Name: name, Kind: types.EgressListKindHTTPS, Knob: knob, URL: "https://lists.example.com/" + name,
		RefreshIntervalS: 3600, Revision: "r1", Entries: []types.EgressListEntry{{Entry: "pypi.org"}},
		FetchedAt: now, LastAttemptAt: now, Bindings: bindings,
	}
}

func boundaryBinding() types.EgressListBinding {
	return types.EgressListBinding{ListTarget: types.ListTarget{Kind: types.ListTargetBoundary}, Knob: "ignored"}
}

func unitBinding(id uuid.UUID) types.EgressListBinding {
	return types.EgressListBinding{ListTarget: types.ListTarget{Kind: types.ListTargetUnit, UnitID: &id}, Knob: "ignored"}
}

// putAtomic is PutEgressListSourceQ in its own transaction, as every caller runs it: a refusal leaves no row behind.
func putAtomic(t *testing.T, pool *pgxpool.Pool, src types.EgressListSource, by string) (types.EgressListSource, error) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out, err := store.PutEgressListSourceQ(ctx, tx, src, by)
	if err != nil {
		_ = tx.Rollback(ctx)
		return types.EgressListSource{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return out, nil
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// TestPG_EgressListSource_PutGetUpdateAndStatus: a put of a new source stores generation 1 and its bindings with
// the source's own knob, an update raises the generation by one and replaces the bindings (fails on the old code
// at "generation after update"), and a failure then a good refresh leave the status cleared with no generation bump.
func TestPG_EgressListSource_PutGetUpdateAndStatus(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	u1 := seedGovernanceUnit(t, st, "ls-u1")
	u2 := seedGovernanceUnit(t, st, "ls-u2")

	created, err := store.PutEgressListSourceQ(ctx, pool, listSourceFixture("alpha", "allowed_domains", boundaryBinding(), unitBinding(u1.ID)), "ann")
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == uuid.Nil || created.Generation != 1 || created.CreatedBy != "ann" || created.UpdatedBy != "ann" {
		t.Fatalf("created = %+v, want an id, generation 1, created_by and updated_by ann", created)
	}
	if len(created.Bindings) != 2 || created.Bindings[0].Kind != types.ListTargetBoundary || created.Bindings[1].Knob != "allowed_domains" {
		t.Fatalf("bindings = %+v, want the boundary then the unit, each with the source's knob", created.Bindings)
	}
	got, err := st.GetEgressListSourceByName(ctx, "alpha")
	if err != nil || got.ID != created.ID || len(got.Entries) != 1 || got.Entries[0].Entry != "pypi.org" {
		t.Fatalf("get by name = %+v, %v", got, err)
	}
	if _, err := st.GetEgressListSourceByName(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get of an unknown name = %v, want ErrNotFound", err)
	}

	upd := created
	upd.Revision, upd.Bindings = "r2", []types.EgressListBinding{unitBinding(u2.ID)}
	upd.Entries = []types.EgressListEntry{{Entry: "*.example.com", Reason: "vendor mirror"}}
	after, err := store.PutEgressListSourceQ(ctx, pool, upd, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if after.Generation != 2 || after.UpdatedBy != "bob" || after.CreatedBy != "ann" {
		t.Fatalf("generation after update = %d (updated_by %q, created_by %q), want 2, bob, ann", after.Generation, after.UpdatedBy, after.CreatedBy)
	}
	if len(after.Bindings) != 1 || *after.Bindings[0].UnitID != u2.ID || after.Entries[0].Reason != "vendor mirror" {
		t.Fatalf("after update = %+v, want the one binding on u2 and the new entries", after)
	}
	if list, err := st.ListEgressListSources(ctx); err != nil || len(list) != 1 || len(list[0].Bindings) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}

	t0 := time.Now().UTC().Truncate(time.Microsecond)
	if err := store.RecordEgressListFailureQ(ctx, pool, after.ID, "fetch_failed", t0); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordEgressListFailureQ(ctx, pool, after.ID, "http_status", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	failed, _ := st.GetEgressListSourceByName(ctx, "alpha")
	if failed.LastError != "http_status" || failed.FailingSince == nil || !failed.FailingSince.Equal(t0) || !failed.LastAttemptAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("after two failures: %+v, want the last class, failing_since the first failure, last attempt the second", failed)
	}
	if due, err := st.ListEgressListSourcesDue(ctx, t0.Add(time.Minute+time.Hour-time.Second)); err != nil || len(due) != 0 {
		t.Fatalf("due before the interval ends = %+v, %v", due, err)
	}
	if due, err := st.ListEgressListSourcesDue(ctx, t0.Add(time.Minute+time.Hour)); err != nil || len(due) != 1 {
		t.Fatalf("due when the interval ends = %+v, %v", due, err)
	}
	t1 := t0.Add(2 * time.Hour)
	if err := store.SetEgressListContentQ(ctx, pool, after.ID, "r3", []types.EgressListEntry{{Entry: "pypi.org"}}, t1); err != nil {
		t.Fatal(err)
	}
	good, _ := st.GetEgressListSourceByName(ctx, "alpha")
	if good.Revision != "r3" || good.LastError != "" || good.FailingSince != nil || !good.FetchedAt.Equal(t1) || !good.LastAttemptAt.Equal(t1) || good.Generation != 2 {
		t.Fatalf("after a good refresh: %+v, want status cleared, times = t1, generation still 2", good)
	}
	if err := store.SetEgressListContentQ(ctx, pool, uuid.New(), "r", nil, t1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("content of an unknown source = %v, want ErrNotFound", err)
	}
}

// TestPG_EgressListSource_KnobUniqueAndShape: one (target, knob) has one source (fails on the old code at the
// second put), the holder names it, a delete frees it through the cascade, an unknown unit is ErrNotFound, and a
// source whose fields do not fit its kind is refused.
func TestPG_EgressListSource_KnobUniqueAndShape(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	u := seedGovernanceUnit(t, st, "ls-knob-u")

	a, err := putAtomic(t, pool, listSourceFixture("a", "allowed_domains", boundaryBinding()), "ann")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := putAtomic(t, pool, listSourceFixture("b", "allowed_domains", boundaryBinding()), "ann"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a second source on the same boundary knob = %v, want ErrConflict", err)
	}
	// A second source of the same name is ErrConflict, so two racing creates are told apart from a fault.
	dup := listSourceFixture("a", "denied_domains")
	if _, err := putAtomic(t, pool, dup, "ann"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a second source named a = %v, want ErrConflict", err)
	}
	if _, err := putAtomic(t, pool, listSourceFixture("b", "denied_domains", boundaryBinding(), unitBinding(u.ID)), "ann"); err != nil {
		t.Fatalf("the other knob, and a unit, are free: %v", err)
	}
	id, name, ok, err := store.EgressListKnobHolderQ(ctx, pool, types.ListTarget{Kind: types.ListTargetBoundary}, "allowed_domains")
	if err != nil || !ok || id != a.ID || name != "a" {
		t.Fatalf("holder = %v %q %v %v, want a", id, name, ok, err)
	}
	if _, _, ok, _ := store.EgressListKnobHolderQ(ctx, pool, types.ListTarget{Kind: types.ListTargetUnit, UnitID: &u.ID}, "allowed_domains"); ok {
		t.Fatal("the unit's allowed_domains has no holder")
	}
	if err := store.DeleteEgressListSourceQ(ctx, pool, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteEgressListSourceQ(ctx, pool, a.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
	if _, _, ok, _ := store.EgressListKnobHolderQ(ctx, pool, types.ListTarget{Kind: types.ListTargetBoundary}, "allowed_domains"); ok {
		t.Fatal("the delete left the boundary knob held (the bindings must cascade)")
	}
	if _, err := putAtomic(t, pool, listSourceFixture("c", "allowed_domains", unitBinding(uuid.New())), "ann"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a binding to an unknown unit = %v, want ErrNotFound", err)
	}
	bad := listSourceFixture("d", "allowed_domains")
	bad.Kind, bad.Repo, bad.Path = types.EgressListKindGitHub, "org/repo", "list.txt" // still carries its url
	if _, err := putAtomic(t, pool, bad, "ann"); pgCode(err) != "23514" {
		t.Fatalf("a github source with a url = %v, want a check violation", err)
	}
}

// TestPG_ListStamps: Set replaces one knob's stamp, Clear removes it only for the source it names (another
// source's stamp stays, and Clear reports false), on a unit and on the boundary; and a unit or boundary write
// leaves list_stamps as stored (fails on the old code at "after the write").
func TestPG_ListStamps(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	unit := seedGovernanceUnit(t, st, "ls-stamp-u")
	if _, err := store.PutBoundaryQ(ctx, pool, types.BoundaryWrite{Mode: types.BoundaryNoLimits}, "ann"); err != nil {
		t.Fatal(err)
	}
	s1, s2 := uuid.New(), uuid.New()
	targets := map[string]types.ListTarget{
		"unit":     {Kind: types.ListTargetUnit, UnitID: &unit.ID},
		"boundary": {Kind: types.ListTargetBoundary},
	}
	read := func(name string) types.ListStamps {
		t.Helper()
		if name == "unit" {
			u, err := store.GetGovernanceUnitQ(ctx, pool, unit.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			return u.ListStamps
		}
		b, err := store.GetBoundaryQ(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		return b.ListStamps
	}
	for name, tgt := range targets {
		if read(name) != nil {
			t.Fatalf("%s: an empty list_stamps must read as nil, got %v", name, read(name))
		}
		if err := store.SetListStampQ(ctx, pool, tgt, "allowed_domains", types.ListStamp{SourceID: s1, Source: "one", Revision: "r1"}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetListStampQ(ctx, pool, tgt, "denied_domains", types.ListStamp{SourceID: s2, Source: "two", Revision: "r9"}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetListStampQ(ctx, pool, tgt, "allowed_domains", types.ListStamp{SourceID: s1, Source: "one", Revision: "r2"}); err != nil {
			t.Fatal(err)
		}
		if got := read(name); len(got) != 2 || got["allowed_domains"].Revision != "r2" || got["denied_domains"].SourceID != s2 {
			t.Fatalf("%s: stamps = %+v, want r2 for allowed and source two's denied", name, got)
		}
	}

	// A write of the unit and of the boundary keeps the stamps.
	renamed := unit
	renamed.Name = "ls-stamp-u2"
	if _, err := st.UpsertGovernanceUnit(ctx, renamed); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutBoundaryQ(ctx, pool, types.BoundaryWrite{Mode: types.BoundaryHardLimits}, "bob"); err != nil {
		t.Fatal(err)
	}
	for name := range targets {
		if got := read(name); len(got) != 2 {
			t.Fatalf("%s: stamps after the write = %+v, want both kept", name, got)
		}
	}

	for name, tgt := range targets {
		if ok, err := store.ClearListStampQ(ctx, pool, tgt, "denied_domains", s1); err != nil || ok {
			t.Fatalf("%s: clearing another source's stamp = %v, %v, want false", name, ok, err)
		}
		if ok, err := store.ClearListStampQ(ctx, pool, tgt, "allowed_domains", s1); err != nil || !ok {
			t.Fatalf("%s: clearing its own stamp = %v, %v, want true", name, ok, err)
		}
		if ok, _ := store.ClearListStampQ(ctx, pool, tgt, "allowed_domains", s1); ok {
			t.Fatalf("%s: a second clear reported a removal", name)
		}
		if got := read(name); len(got) != 1 || got["denied_domains"].SourceID != s2 {
			t.Fatalf("%s: stamps after the clear = %+v, want only source two's", name, got)
		}
	}
	if err := store.SetListStampQ(ctx, pool, types.ListTarget{Kind: types.ListTargetUnit, UnitID: ptr(uuid.New())}, "allowed_domains", types.ListStamp{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a stamp on an unknown unit = %v, want ErrNotFound", err)
	}
}

func ptr[T any](v T) *T { return &v }

// listCredentialExpiry is a UTC date (the expires_on column is a DATE) the given number of years after today.
func listCredentialExpiry(years int) time.Time {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(years, 0, 0)
}

func credentialFixture(source string) types.EgressListCredential {
	return types.EgressListCredential{
		SourceName: source, ProviderRow: "ado", Base: "https://dev.azure.com/org", Project: "p", Repository: "r",
		Ref: "", Path: "/allow.txt", ExpiresOn: listCredentialExpiry(1),
		CreatedBy: "ann", PutDeadline: time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond),
	}
}

// TestPG_EgressListCredential_VersionRules: an inserted version is writing with its derived secret name; one active
// version per source name; retirement is terminal, nothing goes back to writing, and each frozen column refuses a
// change (each fails on the old code at its own statement), while state, retired_at and secret_deleted_at move.
func TestPG_EgressListCredential_VersionRules(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)

	c1, err := store.InsertEgressListCredentialQ(ctx, pool, credentialFixture("ado-src"))
	if err != nil {
		t.Fatal(err)
	}
	if c1.State != types.ListCredentialWriting || c1.SecretName != types.EgressListCredentialSecretName(c1.ID) || c1.CreatedAt.IsZero() {
		t.Fatalf("inserted = %+v, want writing and the derived secret name", c1)
	}
	c2, err := store.InsertEgressListCredentialQ(ctx, pool, credentialFixture("ado-src"))
	if err != nil {
		t.Fatal(err)
	}
	if list, err := st.ListEgressListCredentials(ctx, "ado-src"); err != nil || len(list) != 2 || list[0].ID != c1.ID {
		t.Fatalf("list = %+v, %v, want both, oldest first", list, err)
	}
	exec := func(sql string, args ...any) error { _, err := pool.Exec(ctx, sql, args...); return err }
	for _, to := range []string{"staged", "active"} {
		if err := exec(`UPDATE egress_list_credentials SET state = $2 WHERE id = $1`, c1.ID, to); err != nil {
			t.Fatalf("writing to %s: %v", to, err)
		}
	}
	if err := exec(`UPDATE egress_list_credentials SET state = 'active' WHERE id = $1`, c2.ID); pgCode(err) != "23505" {
		t.Fatalf("a second active version of the source = %v, want a unique violation", err)
	}
	if err := exec(`UPDATE egress_list_credentials SET state = 'writing' WHERE id = $1`, c1.ID); pgCode(err) != "23514" {
		t.Fatalf("an active version back to writing = %v, want a check violation", err)
	}
	frozen := map[string]any{
		"id": uuid.New(), "source_name": "other", "secret_name": "other", "provider_row": "x", "base": "x", "project": "x",
		"repository": "x", "ref": "main", "path": "/other.txt", "expires_on": listCredentialExpiry(2),
		"created_by": "eve", "created_at": time.Now().Add(-time.Hour), "put_deadline": time.Now().Add(time.Hour),
	}
	for col, v := range frozen {
		if err := exec(`UPDATE egress_list_credentials SET `+col+` = $2 WHERE id = $1`, c1.ID, v); pgCode(err) != "23514" {
			t.Errorf("a change of %s = %v, want a check violation", col, err)
		}
	}
	if err := exec(`UPDATE egress_list_credentials SET state = 'retired', retired_at = now() WHERE id = $1`, c1.ID); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"active", "staged", "writing"} {
		if err := exec(`UPDATE egress_list_credentials SET state = $2 WHERE id = $1`, c1.ID, to); pgCode(err) != "23514" {
			t.Errorf("a retired version to %s = %v, want a check violation", to, err)
		}
	}
	if err := exec(`UPDATE egress_list_credentials SET secret_deleted_at = now() WHERE id = $1`, c1.ID); err != nil {
		t.Fatalf("marking a retired version's secret deleted: %v", err)
	}
	if got, err := store.GetEgressListCredentialForUpdateQ(ctx, pool, c1.ID); err != nil || got.State != types.ListCredentialRetired || got.SecretDeletedAt == nil {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if _, err := store.GetEgressListCredentialForUpdateQ(ctx, pool, uuid.New()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get of an unknown version = %v, want ErrNotFound", err)
	}
}

// TestPG_TransitionListCredential: a from-state miss is ErrNotFound and writes no audit row (fails on the old code
// at the miss count), a hit changes the state, sets retired_at for retired and appends the one prepared row, a
// from holding retired is refused before any statement, and a source's credential pointer moves with a generation bump.
func TestPG_TransitionListCredential(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	c, err := store.InsertEgressListCredentialQ(ctx, pool, credentialFixture("ado-src"))
	if err != nil {
		t.Fatal(err)
	}
	action := "governance.list_source.credential." + uuid.NewString()
	ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "ann", Action: action, Outcome: "success"}
	auditRows := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = $1`, action).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	run := func(from []string, to string, ev *types.AuditEvent) error {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		err = store.TransitionListCredentialQ(ctx, tx, c.ID, from, to, ev)
		if err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		return tx.Commit(ctx)
	}
	if err := run([]string{"staged"}, "active", &ev); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a from-state miss = %v, want ErrNotFound", err)
	}
	if n := auditRows(); n != 0 {
		t.Fatalf("a miss left %d audit rows, want none", n)
	}
	if err := run([]string{"retired", "writing"}, "staged", &ev); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a from holding retired = %v, want a refusal", err)
	}
	if err := run([]string{"writing"}, "staged", &ev); err != nil {
		t.Fatal(err)
	}
	if n := auditRows(); n != 1 {
		t.Fatalf("a hit left %d audit rows, want one", n)
	}
	if err := run([]string{"staged"}, "retired", nil); err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetEgressListCredentialForUpdateQ(ctx, pool, c.ID)
	if got.State != types.ListCredentialRetired || got.RetiredAt == nil {
		t.Fatalf("after retiring: %+v, want retired with retired_at", got)
	}
	if err := store.TransitionListCredentialQ(ctx, pool, c.ID, []string{"writing"}, "staged", &ev); err == nil {
		t.Fatal("a transition on a pool (not a transaction) must be refused")
	}

	src := listSourceFixture("ado-src", "allowed_domains")
	src.Kind, src.URL, src.ProviderRow, src.Repo, src.Path = types.EgressListKindAzureDevOps, "", "ado", "r", "/allow.txt"
	stored, err := store.PutEgressListSourceQ(ctx, pool, src, "ann")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetEgressListSourceCredentialQ(ctx, pool, stored.ID, &c.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEgressListSourceCredentialQ(ctx, pool, stored.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.SetEgressListSourceCredentialQ(ctx, pool, uuid.New(), nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("credential of an unknown source = %v, want ErrNotFound", err)
	}
	if after, _ := store.GetEgressListSourceForUpdateQ(ctx, pool, stored.ID); after.Generation != 3 || after.CredentialID != nil {
		t.Fatalf("after two credential changes: generation %d credential %v, want 3 and none", after.Generation, after.CredentialID)
	}
}

// TestPG_EgressListSource_ErasureClearsThePersonsName: erasing a person's governance personal fields blanks their
// principal from created_by and updated_by of every list source and touches no other source, no other column and
// no generation (fails on the old code at "ann's creator"); a retry changes nothing.
func TestPG_EgressListSource_ErasureClearsThePersonsName(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)

	both, err := store.PutEgressListSourceQ(ctx, pool, listSourceFixture("by-ann", "allowed_domains"), "ann")
	if err != nil {
		t.Fatal(err)
	}
	// bob created it and ann last changed it.
	mixed, err := store.PutEgressListSourceQ(ctx, pool, listSourceFixture("by-bob", "denied_domains"), "bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutEgressListSourceQ(ctx, pool, mixed, "ann"); err != nil {
		t.Fatal(err)
	}
	other, err := store.PutEgressListSourceQ(ctx, pool, listSourceFixture("by-cy", "allowed_domains", boundaryBinding()), "cy")
	if err != nil {
		t.Fatal(err)
	}

	read := func(id uuid.UUID) (createdBy, updatedBy string, generation int64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT created_by, updated_by, generation FROM egress_list_sources WHERE id = $1`, id).
			Scan(&createdBy, &updatedBy, &generation); err != nil {
			t.Fatal(err)
		}
		return
	}
	for i := 0; i < 2; i++ { // the second pass is the idempotent retry
		if _, err := st.EraseGovernanceChangePersonalFields(ctx, []string{"ann"}, nil); err != nil {
			t.Fatal(err)
		}
		if c, u, g := read(both.ID); c != "" || u != "" || g != 1 {
			t.Errorf("ann's creator = %q, %q generation %d, want both blank and generation 1", c, u, g)
		}
		if c, u, g := read(mixed.ID); c != "bob" || u != "" || g != 2 {
			t.Errorf("a source bob created and ann changed = %q, %q generation %d, want bob and a blank updater, generation 2", c, u, g)
		}
		if c, u, g := read(other.ID); c != "cy" || u != "cy" || g != 1 {
			t.Errorf("another person's source = %q, %q generation %d, want it untouched", c, u, g)
		}
	}
}
