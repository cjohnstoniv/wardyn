// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// GET /scim/status under an issuer that serves two tenants lists the stuck group removals and the drives to
// reclaim of this tenant's people only, and the other tenant's rows are left out before each read's limit: a
// full page of them, older failures and newer purges, neither shows nor crowds this tenant's rows out.
func TestSCIMStatus_OtherTenantRowsNeitherShowNorFillThePage(t *testing.T) {
	e := newSCIMEnv(t)
	ctx := context.Background()
	drive, err := e.st.UpsertUserDrive(ctx, *driveFixture(nil), false)
	if err != nil {
		t.Fatal(err)
	}
	people := func(tenant, label string, n int) []uuid.UUID {
		t.Helper()
		rows, err := e.pool.Query(ctx, `INSERT INTO principal_identities (issuer, tenant_id, object_id, scim_user_name)
			SELECT $1, $2, $3 || g, $3 || g FROM generate_series(1, $4::int) g RETURNING id`, e.issuer, tenant, label, n)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil || len(ids) != n {
			t.Fatalf("seeded %d %s people (%v), want %d", len(ids), label, err, n)
		}
		return ids
	}
	n := max(scimStatusListCap, scimStatusAuditScan)
	own := people(e.tenant, "own-", n)
	foreign := people(sweepOtherTenant, "foreign-", n)

	// A failing group removal for each person; the other tenant's are older, so they would come first.
	for _, c := range []struct {
		ids []uuid.UUID
		age time.Duration
	}{{foreign, 2 * time.Hour}, {own, time.Hour}} {
		if _, err := e.pool.Exec(ctx, `INSERT INTO deprovision_jobs (identity_id, kind, step, target, state, attempts, last_error, created_at, updated_at)
			SELECT id, 'group_remove', 'sessions', gen_random_uuid()::text, 'pending', 1, 'the removal failed', now() - make_interval(secs => $2), now() - make_interval(secs => $2)
			FROM unnest($1::uuid[]) id`, c.ids, c.age.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	// A purge row for each person listing the live drive; the other tenant's are newer, so the newest-first
	// scan would read them first.
	for _, ids := range [][]uuid.UUID{own, foreign} {
		for _, id := range ids {
			ev := types.AuditEvent{
				ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: scimActor,
				Action: "person.deprovision", Target: id.String(), Outcome: "success",
				Data: mustJSON(map[string]any{"kind": store.JobKindPurge, "drives": []string{drive.Name}}),
			}
			if err := store.InsertAuditEvent(ctx, e.pool, &ev); err != nil {
				t.Fatal(err)
			}
		}
	}

	got := e.scimStatusOf(e.a)
	if len(got.Pending) != scimStatusListCap {
		t.Errorf("pending = %d rows, want a full page of %d", len(got.Pending), scimStatusListCap)
	}
	for _, p := range got.Pending {
		if !strings.HasPrefix(p.Person, "own-") || p.Step != "sessions" {
			t.Fatalf("pending row %+v, want only this tenant's people", p)
		}
	}
	if len(got.Drives) != scimStatusAuditScan {
		t.Errorf("drives = %d rows, want a full scan of %d", len(got.Drives), scimStatusAuditScan)
	}
	for _, d := range got.Drives {
		if !strings.HasPrefix(d.Person, "own-") || d.Drive != drive.Name {
			t.Fatalf("drive row %+v, want only this tenant's people", d)
		}
	}
}
