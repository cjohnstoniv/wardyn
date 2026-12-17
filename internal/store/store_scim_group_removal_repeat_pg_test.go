// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// A repeat of a finished removal changes nothing, so it leaves a group a later sign-in recorded. A removal still
// pending, and a pair whose only ledger rows are owed refusal rows (no removal step was ever recorded), are
// narrowed as before, and open their ordinary steps beside the refusal row.
func TestPG_StartGroupRemoval_ARepeatOfAFinishedRemovalNarrowsNothing(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	now := time.Now()
	identity := func(principal string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO principal_identities (principal, issuer, email_lower) VALUES ($1, 'https://idp.example', $2) RETURNING id`,
			principal, principal+"@corp.example").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	signIn := func(principal string) {
		t.Helper()
		if err := st.PutPrincipalGroups(ctx, principal, "", principal+"@corp.example", []string{"eng", "ops"}, false, now); err != nil {
			t.Fatal(err)
		}
	}
	record := func(principal string) []string {
		t.Helper()
		got, err := st.GetPrincipalGroups(ctx, principal, "")
		if err != nil {
			t.Fatalf("%s: %v", principal, err)
		}
		return got.Groups
	}
	start := func(g, id uuid.UUID) {
		t.Helper()
		if err := st.StartGroupRemoval(ctx, g, id); err != nil {
			t.Fatal(err)
		}
	}
	eng, err := st.CreateScimGroup(ctx, "eng", "Engineering", now)
	if err != nil {
		t.Fatal(err)
	}
	ann, ben, cy := identity("sub-ann"), identity("sub-ben"), identity("sub-cy")
	for _, p := range []string{"sub-ann", "sub-ben", "sub-cy"} {
		signIn(p)
	}
	if err := st.AddScimGroupMembers(ctx, eng.ID, []uuid.UUID{ann, ben}, now); err != nil {
		t.Fatal(err)
	}

	// A finished removal, then a later sign-in that records the group again, then the provider repeats the request.
	start(eng.ID, ann)
	if got := record("sub-ann"); !slices.Equal(got, []string{"ops"}) {
		t.Fatalf("after the removal: %v, want ops alone", got)
	}
	for _, step := range store.GroupRemovalSteps {
		if err := st.FinishDeprovisionJob(ctx, ann, store.JobKindGroupRemove, store.JobKey{Step: step, Target: eng.ID.String()}, nil); err != nil {
			t.Fatal(err)
		}
	}
	signIn("sub-ann")
	start(eng.ID, ann)
	if got := record("sub-ann"); !slices.Equal(got, []string{"eng", "ops"}) {
		t.Errorf("after a repeat of the finished removal: %v, want the sign-in's groups left as they were", got)
	}
	jobs, err := st.ListDeprovisionJobs(ctx, ann, store.JobKindGroupRemove)
	if err != nil || len(jobs) != len(store.GroupRemovalSteps) {
		t.Fatalf("ledger = %d rows, %v; want the %d finished steps", len(jobs), err, len(store.GroupRemovalSteps))
	}
	for _, j := range jobs {
		if !j.Done {
			t.Errorf("step %s reopened by a repeat", j.Step)
		}
	}

	// Control: a removal still pending is resumed, and narrows the record a later sign-in wrote.
	start(eng.ID, ben)
	signIn("sub-ben")
	start(eng.ID, ben)
	if got := record("sub-ben"); !slices.Equal(got, []string{"ops"}) {
		t.Errorf("after a repeat of a pending removal: %v, want ops alone", got)
	}

	// Control: only owed refusal rows on the pair, no member row and no removal step ever recorded.
	if _, err := pool.Exec(ctx, `INSERT INTO deprovision_jobs (identity_id, kind, step, target, state, attempts, last_error)
		VALUES ($1, $2, $3, $4, 'pending', 1, $5)`, cy, store.JobKindGroupRemove, store.JobStepRefusalAudit+"denied/test_reason", eng.ID.String(), store.RefusalAuditOwedMsg); err != nil {
		t.Fatal(err)
	}
	start(eng.ID, cy)
	if got := record("sub-cy"); !slices.Equal(got, []string{"ops"}) {
		t.Errorf("a pair with only refusal rows: %v, want ops alone", got)
	}
	// The pair's ordinary steps open beside the refusal row, which stays.
	var ordinary, refusals int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE NOT starts_with(step, $4) AND state = 'pending'), count(*) FILTER (WHERE starts_with(step, $4))
		FROM deprovision_jobs WHERE identity_id = $1 AND kind = $2 AND target = $3`,
		cy, store.JobKindGroupRemove, eng.ID.String(), store.JobStepRefusalAudit).Scan(&ordinary, &refusals); err != nil {
		t.Fatal(err)
	}
	if ordinary != len(store.GroupRemovalSteps) || refusals != 1 {
		t.Errorf("a pair with only a refusal row: %d pending ordinary steps and %d refusal rows, want %d and 1", ordinary, refusals, len(store.GroupRemovalSteps))
	}
}
