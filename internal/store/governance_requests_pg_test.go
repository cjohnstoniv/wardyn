// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Elevations against Postgres (0273_governance_elevation): a membership with an end, the reads that ignore it
// once it has passed, the sweep and the request reads. Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
// Every case mints its own unit and subjects, so these are safe on the shared substrate.
package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func elevationUnit(t *testing.T, st store.PG) types.GovernanceUnit {
	t.Helper()
	u, err := st.UpsertGovernanceUnit(context.Background(), types.GovernanceUnit{Name: "elev-" + uuid.NewString(), CreatedBy: "seed",
		Ceiling: types.RunPolicySpec{MinConfinementClass: types.CC2}})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// elevated inserts a user membership in u that ends at end.
func elevated(t *testing.T, st store.PG, u types.GovernanceUnit, subject string, end time.Time) types.GovernanceMembership {
	t.Helper()
	m := types.GovernanceMembership{ID: uuid.New(), SubjectType: types.CapabilitySubjectUser, Subject: subject, UnitID: u.ID,
		CreatedAt: time.Now().UTC(), CreatedBy: "seed", ExpiresAt: &end}
	if err := store.InsertGovernanceMembershipQ(context.Background(), st.Pool, m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestUpsertMembershipClearsExpiry: an admin's membership write over a live elevation makes it permanent.
func TestUpsertMembershipClearsExpiry(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	u := elevationUnit(t, st)
	sub := "sub-elev-" + uuid.NewString()
	elevated(t, st, u, sub, time.Now().UTC().Add(time.Hour))
	out, err := store.UpsertGovernanceMembershipQ(ctx, pool, types.GovernanceMembership{SubjectType: types.CapabilitySubjectUser, Subject: sub, UnitID: u.ID, Priority: 2, CreatedBy: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if out.ExpiresAt != nil {
		t.Errorf("upsert over an elevation = %+v, want expires_at cleared", out)
	}
	got, err := store.GetGovernanceMembershipByKeyQ(ctx, pool, u.ID, "user", sub, false)
	if err != nil || got.ExpiresAt != nil || got.Priority != 2 {
		t.Errorf("stored row = %+v, %v; want priority 2 and no expiry", got, err)
	}
}

// TestProposeGovernanceChangeStoresNote: a proposal's note is stored with it; one with none stores empties.
func TestProposeGovernanceChangeStoresNote(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	ch := newChange(uuid.NewString())
	ch.Note = &types.ChangeNote{Reason: "on call", Ticket: "INC-42"}
	saved, _, err := st.ProposeGovernanceChange(ctx, ch, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Note == nil || saved.Note.Reason != "on call" || saved.Note.Ticket != "INC-42" {
		t.Errorf("saved note = %+v, want reason and ticket", saved.Note)
	}
	plain, _, err := st.ProposeGovernanceChange(ctx, newChange(uuid.NewString()), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Note != nil {
		t.Errorf("a change proposed with no note reads %+v, want none", plain.Note)
	}
}

// TestElevationReadsIgnoreExpired: the caller and list reads skip a row past its end; the key read sees it.
func TestElevationReadsIgnoreExpired(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	u := elevationUnit(t, st)
	live, ended := "sub-live-"+uuid.NewString(), "sub-ended-"+uuid.NewString()
	elevated(t, st, u, live, time.Now().UTC().Add(time.Hour))
	elevated(t, st, u, ended, time.Now().UTC().Add(-time.Minute))
	for sub, want := range map[string]int{live: 1, ended: 0} {
		ms, err := store.ListMembershipsForQ(ctx, pool, []string{sub}, nil, "")
		if err != nil || len(ms) != want {
			t.Errorf("ListMembershipsForQ(%s) = %d rows, %v; want %d", sub, len(ms), err, want)
		}
	}
	all, err := store.ListGovernanceMembershipsQ(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all {
		if m.Subject == ended {
			t.Errorf("ListGovernanceMembershipsQ lists the ended elevation %+v", m)
		}
	}
	if _, err := store.GetGovernanceMembershipByKeyQ(ctx, pool, u.ID, "user", ended, false); err != nil {
		t.Errorf("the key read of an ended, unswept row: %v, want the row", err)
	}
}

// TestSweepExpiredMemberships: the sweep deletes the rows past their end and returns them, and leaves the
// live ones. DeleteExpiredMembershipAtKeyQ deletes an ended row at one key only.
func TestSweepExpiredMemberships(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	u := elevationUnit(t, st)
	live, ended, atKey := "sub-live-"+uuid.NewString(), "sub-ended-"+uuid.NewString(), "sub-key-"+uuid.NewString()
	elevated(t, st, u, live, time.Now().UTC().Add(time.Hour))
	gone := elevated(t, st, u, ended, time.Now().UTC().Add(-time.Minute))
	keyRow := elevated(t, st, u, atKey, time.Now().UTC().Add(-time.Minute))

	if got, err := store.DeleteExpiredMembershipAtKeyQ(ctx, pool, u.ID, "user", live); err != nil || got != nil {
		t.Errorf("delete at a live key = %+v, %v; want nothing deleted", got, err)
	}
	if got, err := store.DeleteExpiredMembershipAtKeyQ(ctx, pool, u.ID, "user", atKey); err != nil || got == nil || got.ID != keyRow.ID {
		t.Errorf("delete at an ended key = %+v, %v; want %s", got, err, keyRow.ID)
	}
	swept := map[uuid.UUID]bool{}
	for {
		rows, err := st.SweepExpiredMemberships(ctx, time.Now().UTC(), 200)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range rows {
			swept[m.ID] = true
		}
		if len(rows) < 200 {
			break
		}
	}
	if !swept[gone.ID] {
		t.Errorf("the sweep did not return the ended row %s", gone.ID)
	}
	if _, err := store.GetGovernanceMembershipByKeyQ(ctx, pool, u.ID, "user", live, false); err != nil {
		t.Errorf("the live elevation after the sweep: %v, want it kept", err)
	}
}

// TestGovernanceRequestReads: the list holds pending rows and ones decided since the cutoff; the last
// applied read is the newest applied change at the key.
func TestGovernanceRequestReads(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	key := uuid.NewString()
	ch := newChange(key)
	ch.TargetKind = types.GovernanceTargetElevation
	ch.Payload = json.RawMessage(`{"duration":"1h"}`)
	saved, _, err := st.ProposeGovernanceChange(ctx, ch, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.LastAppliedGovernanceChangeQ(ctx, pool, types.GovernanceTargetElevation, key); err != nil || got != nil {
		t.Errorf("last applied before any = %+v, %v; want nil", got, err)
	}
	list, err := st.ListGovernanceRequests(ctx, []string{types.GovernanceTargetElevation}, time.Now().UTC().Add(-24*time.Hour), store.GovernanceRequestCaller{}, store.Page{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range list {
		found = found || c.ID == saved.ID
	}
	if !found {
		t.Errorf("the pending request %s is not listed", saved.ID)
	}
	if _, err := pool.Exec(ctx, `UPDATE governance_changes SET state = 'applied', decided_at = now() - interval '2 days' WHERE id = $1`, saved.ID); err != nil {
		t.Fatal(err)
	}
	got, err := store.LastAppliedGovernanceChangeQ(ctx, pool, types.GovernanceTargetElevation, key)
	if err != nil || got == nil || got.ID != saved.ID {
		t.Errorf("last applied = %+v, %v; want %s", got, err, saved.ID)
	}
	if list, err = st.ListGovernanceRequests(ctx, []string{types.GovernanceTargetElevation}, time.Now().UTC().Add(-24*time.Hour), store.GovernanceRequestCaller{}, store.Page{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.ID == saved.ID {
			t.Errorf("a request decided two days ago is still listed")
		}
	}
}

// TestPendingReadsReachPastTheBound: an older pending change behind more than the list bound of newer pending
// ones is still read, by the pending changes list and by the request list, so a caller that filters by who may
// see a change never loses an older one to newer ones it may not see. A pending request past its expiry on the
// database clock, at its expiry included, is read once, as expired, inside the bound.
func TestPendingReadsReachPastTheBound(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	prefix := "bound-" + uuid.NewString() + "-"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM governance_changes WHERE target_key LIKE $1`, prefix+"%")
	})
	// $5 places expires_at on the database clock, so live and lapsed do not depend on the app clock.
	const seed = `INSERT INTO governance_changes (id, target_kind, op, target_key, payload, diff, base_hash, deployment_hash,
		proposed_by, proposed_at, expires_at)
		SELECT gen_random_uuid(), $1::text, 'update', $2::text || g::text, '{}', '{}', '"b"', '"d"', 'seed', $3::timestamptz,
			now() + $5::int * interval '1 second'
		FROM generate_series(1, $4::int) g`
	now := time.Now().UTC()
	for _, s := range []struct {
		key        string
		proposed   time.Time
		n, expires int
	}{
		{"old-", now.Add(-time.Hour), 1, 3600},
		{"new-", now, store.MaxGovernanceChangeList + 1, 3600},
		{"lapsed-", now.Add(-2 * time.Hour), store.MaxGovernanceChangeList + 1, -3600},
		{"at-", now.Add(-2 * time.Hour), 1, 0},
		{"stale-", now.Add(-72 * time.Hour), 1, -48 * 3600},
	} {
		if _, err := pool.Exec(ctx, seed, types.GovernanceTargetElevation, prefix+s.key, s.proposed, s.n, s.expires); err != nil {
			t.Fatal(err)
		}
	}
	count := func(list []types.GovernanceChange, key, state string) int {
		n := 0
		for _, c := range list {
			if strings.HasPrefix(c.TargetKey, prefix+key) && (state == "" || c.State == state) {
				n++
			}
		}
		return n
	}
	pending, err := st.ListGovernanceChanges(ctx, types.GovernanceChangePending)
	if err != nil || count(pending, "old-1", "") != 1 {
		t.Errorf("the pending changes list (%d rows, %v) misses the older pending change", len(pending), err)
	}
	if n := count(pending, "lapsed-", "") + count(pending, "at-", ""); n != 0 {
		t.Errorf("the pending changes list holds %d changes past their expiry", n)
	}
	requests, err := st.ListGovernanceRequests(ctx, []string{types.GovernanceTargetElevation}, time.Now().UTC().Add(-24*time.Hour), store.GovernanceRequestCaller{}, store.Page{})
	if err != nil {
		t.Fatal(err)
	}
	if count(requests, "old-1", types.GovernanceChangePending) != 1 {
		t.Errorf("the request list (%d rows) misses the older pending request", len(requests))
	}
	if n := count(requests, "at-1", types.GovernanceChangeExpired); n != 1 || count(requests, "at-1", "") != 1 {
		t.Errorf("the request at its expiry is listed %d times as expired, want once", n)
	}
	if n, all := count(requests, "lapsed-", types.GovernanceChangeExpired), count(requests, "lapsed-", ""); n != all || all != store.MaxGovernanceChangeList+1 {
		t.Errorf("the request list holds %d lapsed requests, %d as expired; want all %d, expired", all, n, store.MaxGovernanceChangeList+1)
	}
	if n := count(requests, "stale-", ""); n != 0 {
		t.Errorf("a request that lapsed two days ago is listed %d times", n)
	}
}

// TestListGovernanceRequestsKeepsTheCallersOwnInsideTheBound: more recently decided requests of other people than the
// bound do not push the caller's own older one out, by principal or by email.
func TestListGovernanceRequestsKeepsTheCallersOwnInsideTheBound(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	prefix := "own-" + uuid.NewString() + "-"
	kind := prefix + "kind" // of its own: the rows below would fill every other test's read
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM governance_changes WHERE target_key LIKE $1`, prefix+"%")
	})
	const seed = `INSERT INTO governance_changes (id, target_kind, op, target_key, payload, diff, base_hash, deployment_hash,
		proposed_by, proposed_by_email, proposed_at, expires_at, state, decided_at)
		SELECT gen_random_uuid(), $1::text, 'update', $2::text || g::text, '{}', '{}', '"b"', '"d"', $2::text || 'by', $3::text,
			now() - interval '2 hours', now() + interval '1 hour', 'rejected', now() - $4::int * interval '1 minute'
		FROM generate_series(1, $5::int) g`
	for _, s := range []struct {
		key, email string
		decided, n int
	}{
		{"mine-", "Own@example.com", 60, 1},
		{"other-", "", 1, store.GovernanceRecentRequestsMax},
	} {
		if _, err := pool.Exec(ctx, seed, kind, prefix+s.key, s.email, s.decided, s.n); err != nil {
			t.Fatal(err)
		}
	}
	for _, caller := range []store.GovernanceRequestCaller{{Principal: prefix + "mine-by"}, {Principal: "x", Email: "own@example.com"}} {
		list, err := st.ListGovernanceRequests(ctx, []string{kind}, time.Now().UTC().Add(-24*time.Hour), caller, store.Page{})
		if err != nil {
			t.Fatal(err)
		}
		mine := 0
		for _, c := range list {
			if c.TargetKey == prefix+"mine-1" {
				mine++
			}
		}
		if mine != 1 {
			t.Errorf("%+v reads their own request %d times in %d rows, want once", caller, mine, len(list))
		}
	}
}

// TestListGovernanceRequestsPagesInAStableOrder: the candidate set is cut by Page in the order proposed_at
// then id, newest first, so rows proposed at the same instant are not repeated or skipped from one page to
// the next, and a row past the first page is read on a later one.
func TestListGovernanceRequestsPagesInAStableOrder(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	prefix := "page-" + uuid.NewString() + "-"
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM governance_changes WHERE target_key LIKE $1`, prefix+"%")
	})
	// Seven pending requests proposed at one instant, so the id alone orders them.
	if _, err := pool.Exec(ctx, `INSERT INTO governance_changes (id, target_kind, op, target_key, payload, diff, base_hash, deployment_hash,
		proposed_by, proposed_at, expires_at)
		SELECT gen_random_uuid(), $1::text, 'update', $2::text || g::text, '{}', '{}', '"b"', '"d"', 'seed', $3::timestamptz,
			now() + interval '1 hour'
		FROM generate_series(1, 7) g`, types.GovernanceTargetElevation, prefix, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	kinds := []string{types.GovernanceTargetElevation}
	since := time.Now().UTC().Add(-24 * time.Hour)
	all, err := st.ListGovernanceRequests(ctx, kinds, since, store.GovernanceRequestCaller{}, store.Page{})
	if err != nil {
		t.Fatal(err)
	}
	var walked []types.GovernanceChange
	for offset := 0; ; offset += 3 {
		page, err := st.ListGovernanceRequests(ctx, kinds, since, store.GovernanceRequestCaller{}, store.Page{Limit: 3, Offset: offset})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > 3 {
			t.Fatalf("a page of 3 holds %d rows", len(page))
		}
		walked = append(walked, page...)
		if len(page) < 3 {
			break
		}
	}
	if len(walked) != len(all) {
		t.Fatalf("the pages read %d requests, the whole set holds %d", len(walked), len(all))
	}
	for i := range all {
		if walked[i].ID != all[i].ID {
			t.Fatalf("row %d differs between the pages and the whole set: %s vs %s", i, walked[i].ID, all[i].ID)
		}
	}
	seeded := 0
	for _, c := range walked {
		if strings.HasPrefix(c.TargetKey, prefix) {
			seeded++
		}
	}
	if seeded != 7 {
		t.Errorf("the pages hold %d of the 7 seeded requests, want each once", seeded)
	}
}

// TestSweepExpiredMembershipsAuditedKeepsTheRowAndItsEventTogether: the sweep that appends events deletes
// exactly the ended rows it was given, appends one event for each in the same transaction and carries the
// change id the row named; a row it was not given, a live row and a second sweep add nothing.
func TestSweepExpiredMembershipsAuditedKeepsTheRowAndItsEventTogether(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	u := elevationUnit(t, st)
	ended := elevated(t, st, u, "sub-audited-"+uuid.NewString(), time.Now().UTC().Add(-time.Minute))
	other := elevated(t, st, u, "sub-audited-other-"+uuid.NewString(), time.Now().UTC().Add(-time.Minute))
	live := elevated(t, st, u, "sub-audited-live-"+uuid.NewString(), time.Now().UTC().Add(time.Hour))
	change := uuid.New()
	if err := store.SetMembershipChangeQ(ctx, pool, ended.ID, change); err != nil {
		t.Fatal(err)
	}
	due, err := st.ListExpiredMemberships(ctx, time.Now().UTC(), 200)
	if err != nil {
		t.Fatal(err)
	}
	var got *store.ExpiredMembership
	for i := range due {
		if due[i].ID == ended.ID {
			got = &due[i]
		}
	}
	if got == nil || got.ChangeID == nil || *got.ChangeID != change {
		t.Fatalf("listed ended row = %+v, want it with change %s", got, change)
	}
	event := func(m types.GovernanceMembership) types.AuditEvent {
		return types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "wardynd",
			Action: "governance.elevation.expire", Target: m.ID.String(), Outcome: "success", Data: json.RawMessage(`{}`)}
	}
	events := map[uuid.UUID]types.AuditEvent{ended.ID: event(ended), live.ID: event(live)}
	written, err := st.SweepExpiredMembershipsAudited(ctx, time.Now().UTC(), events)
	if err != nil || len(written) != 1 || written[0].Target != ended.ID.String() || written[0].RowHash == "" {
		t.Fatalf("sweep wrote %+v, %v; want one hashed event for the ended row", written, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM governance_memberships WHERE id = ANY($1::uuid[])`, []uuid.UUID{other.ID, live.ID}).Scan(&n); err != nil || n != 2 {
		t.Errorf("rows left of the unlisted ended row and the live one = %d, %v; want 2", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'governance.elevation.expire' AND target = ANY($1)`,
		[]string{ended.ID.String(), live.ID.String()}).Scan(&n); err != nil || n != 1 {
		t.Errorf("expire events for the two given rows = %d, %v; want 1", n, err)
	}
	again, err := st.SweepExpiredMembershipsAudited(ctx, time.Now().UTC(), events)
	if err != nil || len(again) != 0 {
		t.Errorf("second sweep wrote %+v, %v; want nothing", again, err)
	}
}
