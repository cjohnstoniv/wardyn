// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

// AuditFilter renders twice — SQL for the Pager path, Go for the fetch-all
// fallback — and a predicate the two disagree on answers a filtered request
// with the wrong events on one of them. This pins the equivalence on a real
// server: for every filter combination, the paged SQL answer and the Go filter
// over the unfiltered feed must return the same ids in the same order.
//
// Guarded by WARDYN_TEST_PG: skipped cleanly when unset, must PASS when set.

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestPG_AuditFilterSQLAgreesWithGo(t *testing.T) {
	pool := throwawayDatabase(t)
	ctx := context.Background()
	testutil.MarkSchemaUpgraded(t, pool) // no seed row: the unfiltered feed is exactly what the test wrote
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pg := store.NewPG(pool)

	base := time.Now().UTC().Truncate(time.Second)
	runA, runB := uuid.New(), uuid.New()
	// "runA.probe" is there for ActionPrefix "run_": a LIKE rendering would
	// read the underscore as a wildcard and match it; starts_with and Go do not.
	actions := []string{"run.kill", "run.create", "runA.probe", "credential.mint", "credential.revoke", "egress.deny", "secret.write"}
	actors := []string{"alice@corp.example", "Alice@corp.example", "bob@corp.example", "wardynd"}
	actorTypes := []types.ActorType{types.ActorHuman, types.ActorAgent, types.ActorSystem}
	outcomes := []string{"success", "failure", "denied"}
	const n = 200
	for i := 0; i < n; i++ {
		var run *uuid.UUID
		switch i % 5 {
		case 0:
			run = &runA
		case 1:
			run = &runB
		}
		ev := types.AuditEvent{
			ID: uuid.New(),
			// Times deliberately out of insertion order, so an ORDER BY time
			// where seq is meant (or the reverse) changes the answer.
			Time:      base.Add(time.Duration((i*37)%n) * time.Minute),
			RunID:     run,
			ActorType: actorTypes[i%len(actorTypes)],
			Actor:     actors[(i/3)%len(actors)],
			Action:    actions[(i*7)%len(actions)],
			Outcome:   outcomes[(i/2)%len(outcomes)],
		}
		if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
			t.Fatalf("seed event %d: %v", i, err)
		}
	}

	// Each boundary sits exactly on a seeded event's time: Since is inclusive,
	// Until exclusive, and both renderings must say so.
	since, until := base.Add(40*time.Minute), base.Add(150*time.Minute)
	var filters []store.AuditFilter
	for _, s := range []time.Time{{}, since} {
		for _, u := range []time.Time{{}, until} {
			for _, action := range []string{"", "run.kill"} {
				for _, prefix := range []string{"", "credential.", "run_"} {
					// ActorAlt is the subject a sealed row stores for the person: any
					// other stored actor stands in for it here.
					for _, who := range [][2]string{{"", ""}, {"alice@corp.example", ""}, {"alice@corp.example", "bob@corp.example"}} {
						for _, at := range []types.ActorType{"", types.ActorHuman} {
							for _, outcome := range []string{"", "failure"} {
								filters = append(filters, store.AuditFilter{
									Since: s, Until: u, Action: action, ActionPrefix: prefix,
									Actor: who[0], ActorAlt: who[1], ActorType: at, Outcome: outcome,
								})
							}
						}
					}
				}
			}
		}
	}

	recent, err := pg.QueryRecentAuditEvents(ctx, 0)
	if err != nil {
		t.Fatalf("QueryRecentAuditEvents: %v", err)
	}
	if len(recent) != n {
		t.Fatalf("the unfiltered feed returned %d events, want all %d seeded", len(recent), n)
	}
	trails := map[uuid.UUID][]types.AuditEvent{}
	for _, run := range []uuid.UUID{runA, runB} {
		if trails[run], err = pg.QueryAuditEvents(ctx, run, 0); err != nil {
			t.Fatalf("QueryAuditEvents(%s): %v", run, err)
		}
	}

	nonEmpty := 0
	for _, f := range filters {
		want := eventIDs(f.Keep(recent))
		if len(want) > 0 {
			nonEmpty++
		}
		if got := pagedIDs(t, pg, nil, f); !slices.Equal(got, want) {
			t.Errorf("global feed, filter %+v:\n SQL (paged) = %d ids %v\n Go          = %d ids %v", f, len(got), got, len(want), want)
		}
		for run, trail := range trails {
			want := eventIDs(f.Keep(trail))
			if got := pagedIDs(t, pg, &run, f); !slices.Equal(got, want) {
				t.Errorf("run %s, filter %+v:\n SQL (paged) = %v\n Go          = %v", run, f, got, want)
			}
		}
	}
	// Agreement on empty answers alone would prove nothing.
	if nonEmpty < len(filters)/4 {
		t.Fatalf("only %d of %d filters matched anything: the seed does not exercise the predicates", nonEmpty, len(filters))
	}
}

// pagedIDs walks QueryAuditEventsFilteredPage in small pages, so the answer
// crosses page boundaries the way the export does.
func pagedIDs(t *testing.T, pg store.PG, run *uuid.UUID, f store.AuditFilter) []string {
	t.Helper()
	const size = 7
	var out []string
	for offset := 0; ; offset += size {
		page, err := pg.QueryAuditEventsFilteredPage(context.Background(), run, f, store.Page{Limit: size, Offset: offset})
		if err != nil {
			t.Fatalf("QueryAuditEventsFilteredPage(%+v, offset %d): %v", f, offset, err)
		}
		out = append(out, eventIDs(page)...)
		if len(page) < size {
			return out
		}
	}
}

func eventIDs(evs []types.AuditEvent) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.ID.String())
	}
	return out
}

// DataContains is `data @> $n::jsonb` on the server and dataContains in Go; both
// must pick the same rows, including when newer rows of the same action differ.
func TestPG_AuditFilterDataContainsAgreesWithGo(t *testing.T) {
	pool := throwawayDatabase(t)
	ctx := context.Background()
	testutil.MarkSchemaUpgraded(t, pool) // no seed row: the unfiltered feed is exactly what the test wrote
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pg := store.NewPG(pool)
	base := time.Now().UTC().Truncate(time.Second)
	datas := []string{
		`{"refusal":"ado_pat_policy_blocked","provider_row":"r1","owner":"a"}`,
		`{"refusal":"ado_pat_policy_blocked","provider_row":"r2","owner":"a"}`,
		`{"refusal":"ado_pat_lifespan_policy","provider_row":"r1","owner":"a"}`,
		`{"refusal":"ado_pat_policy_blocked","provider_row":"r1","nested":{"k":[1,2]}}`,
		`{"provider_row":"r1"}`,
		`null`,
	}
	for i, d := range datas {
		ev := types.AuditEvent{
			ID: uuid.New(), Time: base.Add(time.Duration(i) * time.Minute), ActorType: types.ActorSystem,
			Actor: "wardynd", Action: "ado_pat.mint.denied", Outcome: "failure", Data: []byte(d),
		}
		if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	recent, err := pg.QueryRecentAuditEvents(ctx, 0)
	if err != nil || len(recent) != len(datas) {
		t.Fatalf("unfiltered feed: %d events, err %v", len(recent), err)
	}
	wants := map[string]int{
		`{"refusal":"ado_pat_policy_blocked","provider_row":"r1"}`: 2,
		`{"refusal":"ado_pat_policy_blocked"}`:                     3,
		`{"provider_row":"r1"}`:                                    4,
		`{"nested":{"k":[2]}}`:                                     1,
		`{"refusal":"nope"}`:                                       0,
	}
	for want, n := range wants {
		f := store.AuditFilter{Action: "ado_pat.mint.denied", DataContains: want}
		goIDs := eventIDs(f.Keep(recent))
		sqlIDs := pagedIDs(t, pg, nil, f)
		if !slices.Equal(sqlIDs, goIDs) || len(sqlIDs) != n {
			t.Errorf("DataContains %s: SQL %d ids, Go %d ids, want %d (and equal)", want, len(sqlIDs), len(goIDs), n)
		}
	}
}

// DataContainsAny is an OR of `data @> $n::jsonb` on the server and dataContainsAny in Go; both pick the same
// rows. The read is newest first by seq, so of two rows written in the same instant the one written last
// comes first, whichever way round they were written.
func TestPG_AuditFilterDataContainsAnyAgreesWithGoAndFollowsSeq(t *testing.T) {
	pool := throwawayDatabase(t)
	ctx := context.Background()
	testutil.MarkSchemaUpgraded(t, pool)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pg := store.NewPG(pool)
	at := time.Now().UTC().Truncate(time.Second)
	insert := func(slot string) uuid.UUID {
		ev := types.AuditEvent{
			ID: uuid.New(), Time: at, ActorType: types.ActorSystem, Actor: "scim", Action: "scim.user.write",
			Outcome: "success", Data: []byte(`{"slot":"` + slot + `"}`),
		}
		if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
			t.Fatalf("seed %s: %v", slot, err)
		}
		return ev.ID
	}
	bearer := store.AuditFilter{ActionPrefix: "scim.", DataContainsAny: `[{"slot":"primary"},{"slot":"next"}]`}
	for _, order := range [][]string{{"primary", "next"}, {"next", "primary"}} {
		first, second := insert(order[0]), insert(order[1])
		insert("sweeper")
		recent, err := pg.QueryRecentAuditEvents(ctx, 0)
		if err != nil {
			t.Fatalf("unfiltered feed: %v", err)
		}
		sqlIDs, goIDs := pagedIDs(t, pg, nil, bearer), eventIDs(bearer.Keep(recent))
		if !slices.Equal(sqlIDs, goIDs) {
			t.Fatalf("order %v: SQL %v, Go %v, want equal", order, sqlIDs, goIDs)
		}
		// Every row of the two orders so far is a bearer row but the sweeper's; the newest is the one written last.
		if len(sqlIDs) == 0 || sqlIDs[0] != second.String() {
			t.Errorf("order %v: newest bearer row %v, want the one written last %s (first written %s)", order, sqlIDs, second, first)
		}
	}
	for filter, n := range map[string]int{`[{"slot":"sweeper"}]`: 2, `[{"slot":"primary"},{"slot":"sweeper"}]`: 4, `[]`: 0, `{"slot":"primary"}`: 0, `[1,"x"]`: 0} {
		f := store.AuditFilter{DataContainsAny: filter}
		sqlIDs := pagedIDs(t, pg, nil, f)
		if len(sqlIDs) != n {
			t.Errorf("DataContainsAny %s: %d rows, want %d", filter, len(sqlIDs), n)
		}
	}
}

// DataNotContains is `(data @> $n::jsonb) IS NOT TRUE` on the server and the negated dataContains in Go: both leave
// out only the rows whose data contains the object, and keep a row with other data, a JSON null or none of the key.
func TestPG_AuditFilterDataNotContainsAgreesWithGo(t *testing.T) {
	pool := throwawayDatabase(t)
	ctx := context.Background()
	testutil.MarkSchemaUpgraded(t, pool)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pg := store.NewPG(pool)
	at := time.Now().UTC().Truncate(time.Second)
	insert := func(data string) string {
		ev := types.AuditEvent{
			ID: uuid.New(), Time: at, ActorType: types.ActorAgent, Actor: "spiffe://wardyn.local/run/x", Action: "egress.deny",
			Outcome: "denied",
		}
		if data != "" {
			ev.Data = []byte(data)
		}
		if err := store.InsertAuditEvent(ctx, pool, &ev); err != nil {
			t.Fatalf("seed %s: %v", data, err)
		}
		return ev.ID.String()
	}
	tagged := insert(`{"host":"gdmf.apple.com","rule_source":"policy:denied","dest_category":"apple_system_service"}`)
	kept := []string{
		insert(`{"host":"example.com","rule_source":"policy:default-deny"}`),
		insert(`{"host":"17.253.144.10","rule_source":"vmnet:udp"}`),
		insert(`{"dest_category":"other"}`),
		insert(""),
	}
	recent, err := pg.QueryRecentAuditEvents(ctx, 0)
	if err != nil {
		t.Fatalf("unfiltered feed: %v", err)
	}
	f := store.AuditFilter{DataNotContains: `{"dest_category":"apple_system_service"}`}
	sqlIDs, goIDs := pagedIDs(t, pg, nil, f), eventIDs(f.Keep(recent))
	if !slices.Equal(sqlIDs, goIDs) {
		t.Fatalf("SQL %v, Go %v, want equal", sqlIDs, goIDs)
	}
	if slices.Contains(sqlIDs, tagged) || len(sqlIDs) != len(kept) {
		t.Fatalf("DataNotContains kept %v, want the %d untagged rows %v", sqlIDs, len(kept), kept)
	}
	for _, id := range kept {
		if !slices.Contains(sqlIDs, id) {
			t.Errorf("DataNotContains left out untagged row %s", id)
		}
	}
	// The zero filter is the unfiltered feed: the tagged row is served.
	if all := pagedIDs(t, pg, nil, store.AuditFilter{ActionPrefix: "egress."}); !slices.Contains(all, tagged) || len(all) != len(kept)+1 {
		t.Errorf("unfiltered egress rows %v, want all %d", all, len(kept)+1)
	}
}
