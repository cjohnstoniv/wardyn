// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_UnbindIdentity: the unbind clears only the principal, so the next sign-in under another one
// binds the row (it was refused before), and it refuses what it must without writing: a row bound to a
// principal other than the one the caller read, an unbound row, a deactivated or purged one, and an
// unknown id.
func TestPG_UnbindIdentity(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	now := time.Now().UTC()
	issuer := "https://login.example/" + uuid.NewString() + "/v2.0"
	tenant, object := uuid.NewString(), uuid.NewString()
	login := func(principal string) (store.PrincipalIdentity, error) {
		return st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: principal, Issuer: issuer, TenantID: tenant, ObjectID: object}, now)
	}

	row, err := login("sub-old")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE principal_identities SET authority_epoch = 5, scim_external_id = 'ext-1' WHERE id = $1`, row.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := login("sub-new"); !errors.Is(err, store.ErrIdentityBindingMismatch) {
		t.Fatalf("sign-in under another sub = %v, want ErrIdentityBindingMismatch", err)
	}

	if err := st.UnbindIdentity(ctx, row.ID, "sub-other"); !errors.Is(err, store.ErrIdentityRebound) {
		t.Fatalf("unbind from a principal the row is not bound to = %v, want ErrIdentityRebound", err)
	}
	if got, _ := st.GetIdentity(ctx, row.ID); got.Principal != "sub-old" {
		t.Fatalf("a refused unbind changed the row: %+v", got)
	}
	// A principal that still holds anything is refused: after the re-bind nothing sweeps it.
	for name, seed := range map[string]string{
		"an API token": `INSERT INTO api_tokens (id, principal, role, name, token_sha256) VALUES (gen_random_uuid(), 'sub-old', 'user', 't', gen_random_uuid()::text)`,
		"an SSH key":   `INSERT INTO ssh_public_keys (fingerprint, principal, role, public_key, name) VALUES ('SHA256:' || gen_random_uuid()::text, 'sub-old', 'member', 'ssh-ed25519 AAAA', 'k')`,
		"a live run":   `INSERT INTO agent_runs (id, created_by, agent, repo, confinement_class, state, spiffe_id, runner_target) VALUES (gen_random_uuid(), 'sub-old', 'claude-code', 'a/b', 'CC2', 'RUNNING', 'spiffe://x/' || gen_random_uuid()::text, 'docker')`,
	} {
		if _, err := pool.Exec(ctx, seed); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
		var inUse *store.PrincipalInUseError
		if err := st.UnbindIdentity(ctx, row.ID, "sub-old"); !errors.As(err, &inUse) {
			t.Fatalf("unbind while the principal holds %s = %v, want *PrincipalInUseError", name, err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM api_tokens WHERE principal = 'sub-old'; DELETE FROM ssh_public_keys WHERE principal = 'sub-old'; DELETE FROM agent_runs WHERE created_by = 'sub-old'`); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := st.GetIdentity(ctx, row.ID); got.Principal != "sub-old" {
		t.Fatalf("a refused unbind changed the row: %+v", got)
	}
	if err := st.UnbindIdentity(ctx, row.ID, "sub-old"); err != nil {
		t.Fatalf("UnbindIdentity: %v", err)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM oidc_session_revocations WHERE sub = 'sub-old'`); n != 1 {
		t.Errorf("%d session cutoffs for the released sub, want 1", n)
	}
	if err := st.UnbindIdentity(ctx, row.ID, "sub-old"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("unbind of an unbound row = %v, want ErrConflict", err)
	}
	bound, err := login("sub-new")
	if err != nil || bound.Principal != "sub-new" || bound.AuthorityEpoch != 5 || bound.ScimExternalID != "ext-1" {
		t.Fatalf("sign-in after the unbind = %+v (%v), want bound to sub-new with the epoch and SCIM linkage kept", bound, err)
	}

	for name, set := range map[string]string{
		"deactivated": `deactivated_at = now()`,
		"purged":      `purged_at = now()`,
	} {
		if _, err := pool.Exec(ctx, `UPDATE principal_identities SET `+set+` WHERE id = $1`, row.ID); err != nil {
			t.Fatal(err)
		}
		if err := st.UnbindIdentity(ctx, row.ID, "sub-new"); !errors.Is(err, store.ErrIdentityDeactivated) {
			t.Errorf("unbind of a %s identity = %v, want ErrIdentityDeactivated", name, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE principal_identities SET deactivated_at = NULL, purged_at = NULL WHERE id = $1`, row.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UnbindIdentity(ctx, uuid.New(), "sub-new"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unbind of an unknown identity = %v, want ErrNotFound", err)
	}
}

// TestPG_UnbindIdentity_RefusesARowWithNoObjectID: a row found only by its principal would be orphaned by an
// unbind (the next sign-in inserts a second row with epoch 0 and no SCIM linkage), so it is refused and left alone.
func TestPG_UnbindIdentity_RefusesARowWithNoObjectID(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	principal := "plain-" + uuid.NewString()
	row, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: principal, Issuer: "https://idp.example/" + uuid.NewString()}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UnbindIdentity(ctx, row.ID, principal); !errors.Is(err, store.ErrIdentityNotRebindable) {
		t.Fatalf("unbind of a row with no object id = %v, want ErrIdentityNotRebindable", err)
	}
	if got, _ := st.GetIdentity(ctx, row.ID); got.Principal != principal {
		t.Fatalf("the row was changed: %+v", got)
	}
}

// TestPG_IdentityGuard_RefusesAWriteQueuedBehindAnUnbind: a guarded token insert whose guard starts after an
// unbind has locked the row waits for it, then re-reads the rows by principal, finds none (the row is unbound
// now) and used to pass, leaving a token under the released sub that no leaver step reaches. The cutoff the
// unbind wrote refuses it instead, and a guarded insert after the cutoff's own moment is unaffected. The
// cutoff is stamped an hour in the past, as a clock that stepped back would: it is ordered by sequence.
func TestPG_IdentityGuard_RefusesAWriteQueuedBehindAnUnbind(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st := store.NewPG(pool)
	issuer := "https://login.example/" + uuid.NewString() + "/v2.0"
	row, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{
		Principal: "sub-old", Issuer: issuer, TenantID: uuid.NewString(), ObjectID: uuid.NewString()}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	// The unbind's transaction, held open between taking the row and committing.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM principal_identities WHERE id = $1 FOR UPDATE`, row.ID); err != nil {
		t.Fatal(err)
	}
	var blockerPID int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		g := store.WithIdentityGuard(ctx, store.IdentityGuard{Principal: "sub-old", Epoch: -1})
		_, err := st.CreateAPIToken(g, types.APIToken{ID: uuid.New(), Principal: "sub-old", Role: "user", UserType: types.UserTypeStandard,
			Name: "racer", CreatedAt: time.Now().UTC()}, "wdn_"+uuid.NewString())
		done <- err
	}()
	// Wait until the guarded insert is blocked on the row lock, so its transaction began before the cutoff.
	deadline := time.Now().Add(10 * time.Second)
	for {
		// pg_stat_activity is snapshotted per transaction; drop the snapshot so each probe reads fresh.
		if _, err := tx.Exec(ctx, `SELECT pg_stat_clear_snapshot()`); err != nil {
			t.Fatal(err)
		}
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND $1 = ANY(pg_blocking_pids(pid))
			AND query ILIKE '%principal_identities%FOR SHARE%')`, blockerPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the guarded insert never queued behind the row lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := tx.Exec(ctx, `UPDATE principal_identities SET principal = NULL WHERE id = $1`, row.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO oidc_session_revocations (sub, revoked_at) VALUES ('sub-old', clock_timestamp() - interval '1 hour')
		ON CONFLICT (sub) DO UPDATE SET revoked_at = EXCLUDED.revoked_at`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if err := <-done; !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("the insert queued behind the unbind = %v, want ErrIdentityDeactivated", err)
	}
	if n := countRows(t, pool, `SELECT count(*) FROM api_tokens WHERE principal = 'sub-old'`); n != 0 {
		t.Fatalf("%d token(s) landed under the released sub, want 0", n)
	}
	// An insert whose guard begins after the cutoff is not the racing case.
	g := store.WithIdentityGuard(ctx, store.IdentityGuard{Principal: "sub-old", Epoch: -1})
	if _, err := st.CreateAPIToken(g, types.APIToken{ID: uuid.New(), Principal: "sub-old", Role: "user", UserType: types.UserTypeStandard,
		Name: "later", CreatedAt: time.Now().UTC()}, "wdn_"+uuid.NewString()); err != nil {
		t.Fatalf("a guarded insert after the cutoff = %v, want it to pass", err)
	}
}

// TestPG_UnbindIdentity_RefusesWhileItHoldsRunners: a claimed runner and an unspent registration token are
// held through the principal the unbind would release, so each refuses it until it is revoked or spent. An
// unclaimed runner can do nothing yet, so it is not counted and does not hold the unbind back.
func TestPG_UnbindIdentity_RefusesWhileItHoldsRunners(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	now := time.Now().UTC()
	row, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "sub-rn", Issuer: "https://login.example/" + uuid.NewString() + "/v2.0",
		TenantID: uuid.NewString(), ObjectID: uuid.NewString()}, now)
	if err != nil {
		t.Fatal(err)
	}
	rn := newRunner("sub-rn")
	if _, err := st.CreateRunner(ctx, rn); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimRunner(ctx, rn.ID, "sub-rn", rn.KeyFingerprint, now); err != nil {
		t.Fatal(err)
	}
	_, tok := mintToken(t, st, "sub-rn", now, now.Add(time.Hour))
	if _, err := st.CreateRunner(ctx, newRunner("sub-rn")); err != nil { // stays unclaimed
		t.Fatal(err)
	}

	var inUse *store.PrincipalInUseError
	if err := st.UnbindIdentity(ctx, row.ID, "sub-rn"); !errors.As(err, &inUse) || inUse.Runners != 1 || inUse.RunnerTokens != 1 {
		t.Fatalf("unbind while the principal holds a runner and a token = %v, want *PrincipalInUseError with one of each", err)
	}
	if _, err := st.RevokeRunner(ctx, rn.ID, now, "admin", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevokeRunnerRegistrationToken(ctx, tok.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := st.UnbindIdentity(ctx, row.ID, "sub-rn"); err != nil {
		t.Fatalf("unbind after the runner is revoked and the token spent: %v", err)
	}
}

// TestPG_UnbindIdentity_RefusesWhileADenyNamesTheSub: a person-keyed capability deny on the old sub refuses the
// unbind, since after the re-bind it would name nobody; an allow on the sub and a deny on the person's email do not.
func TestPG_UnbindIdentity_RefusesWhileADenyNamesTheSub(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	now := time.Now().UTC()
	row, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "Sub-Deny", Issuer: "https://login.example/" + uuid.NewString() + "/v2.0",
		TenantID: uuid.NewString(), ObjectID: uuid.NewString()}, now)
	if err != nil {
		t.Fatal(err)
	}
	grant := func(subject, effect string) uuid.UUID {
		t.Helper()
		id := uuid.New()
		if _, err := pool.Exec(ctx, `INSERT INTO capability_grants (id, subject_type, subject, capability, value, effect, created_by)
			VALUES ($1, 'user', $2, 'launch_runs', 'true', $3, 'admin')`, id, subject, effect); err != nil {
			t.Fatal(err)
		}
		return id
	}
	grant("Sub-Deny", "allow")
	grant("deny@corp.example", "deny")
	deny := grant("sub-deny", "deny") // case differs from the principal: matched like the leaver purge matches

	var inUse *store.PrincipalInUseError
	if err := st.UnbindIdentity(ctx, row.ID, "Sub-Deny"); !errors.As(err, &inUse) || *inUse != (store.PrincipalInUseError{CapabilityDenies: 1}) {
		t.Fatalf("unbind while a deny names the sub = %v, want *PrincipalInUseError with exactly one capability deny", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM capability_grants WHERE id = $1`, deny); err != nil {
		t.Fatal(err)
	}
	if err := st.UnbindIdentity(ctx, row.ID, "Sub-Deny"); err != nil {
		t.Fatalf("unbind once only an allow on the sub and a deny on the email remain: %v", err)
	}
}

// TestPG_UnbindIdentity_RefusesWhileARestrictionNamesTheSub: a restriction with a direct user member on the old sub
// refuses the unbind, once per restriction; restrictions that name the person's email, another user or a group do not.
func TestPG_UnbindIdentity_RefusesWhileARestrictionNamesTheSub(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	now := time.Now().UTC()
	row, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "Sub-Restricted", Issuer: "https://login.example/" + uuid.NewString() + "/v2.0",
		TenantID: uuid.NewString(), ObjectID: uuid.NewString()}, now)
	if err != nil {
		t.Fatal(err)
	}
	put := func(name string, members ...types.RestrictionMember) types.Restriction {
		t.Helper()
		r, err := st.PutRestriction(ctx, restrictionNamed(name+"-"+uuid.NewString(), members...), "admin")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	put("email", userMember("restricted@corp.example"))
	put("other-user", userMember("someone-else"))
	put("group", types.RestrictionMember{SubjectType: types.CapabilitySubjectGroup, Subject: "sub-restricted"})
	named := put("sub", userMember("sub-restricted")) // case differs from the principal: matched like a deny is

	var inUse *store.PrincipalInUseError
	if err := st.UnbindIdentity(ctx, row.ID, "Sub-Restricted"); !errors.As(err, &inUse) || *inUse != (store.PrincipalInUseError{Restrictions: 1}) {
		t.Fatalf("unbind while a restriction names the sub = %v, want *PrincipalInUseError with exactly one restriction", err)
	}
	if _, err := st.DeleteRestriction(ctx, named.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.UnbindIdentity(ctx, row.ID, "Sub-Restricted"); err != nil {
		t.Fatalf("unbind once only restrictions on the email, another user and a group remain: %v", err)
	}
}

// TestPG_MintRunnerRegistrationToken_RefusesADeactivatedOwner: with an identity guard on the context the
// mint is refused for a deactivated owner and goes through for a live one.
func TestPG_MintRunnerRegistrationToken_RefusesADeactivatedOwner(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	now := time.Now().UTC()
	row, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "sub-mint", Issuer: "https://login.example/" + uuid.NewString() + "/v2.0"}, now)
	if err != nil {
		t.Fatal(err)
	}
	mint := func(ctx context.Context) error {
		_, err := st.MintRunnerRegistrationToken(ctx, "wdr_"+uuid.NewString(), types.RunnerRegistrationToken{
			ID: uuid.New(), Owner: "sub-mint", MintedBy: "admin", OrgURLSHA256: "org", CreatedAt: now, ExpiresAt: now.Add(time.Hour)})
		return err
	}
	guarded := store.WithIdentityGuard(ctx, store.IdentityGuard{Principal: "sub-mint", Epoch: -1})
	if err := mint(guarded); err != nil {
		t.Fatalf("mint for a live owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE principal_identities SET deactivated_at = now() WHERE id = $1`, row.ID); err != nil {
		t.Fatal(err)
	}
	if err := mint(guarded); !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("mint for a deactivated owner = %v, want ErrIdentityDeactivated", err)
	}
}

// TestPG_CreateRunner_RefusesADeactivatedOwnerUnderTheGuard: with an identity guard on the context the
// runner insert is refused for a deactivated owner and creates no row; without one it still inserts.
func TestPG_CreateRunner_RefusesADeactivatedOwnerUnderTheGuard(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	now := time.Now().UTC()
	row, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "sub-runner-owner", Issuer: "https://login.example/" + uuid.NewString() + "/v2.0"}, now)
	if err != nil {
		t.Fatal(err)
	}
	guarded := store.WithIdentityGuard(ctx, store.IdentityGuard{Principal: "sub-runner-owner", Epoch: -1})
	if _, err := st.CreateRunner(guarded, newRunner("sub-runner-owner")); err != nil {
		t.Fatalf("create for a live owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE principal_identities SET deactivated_at = now() WHERE id = $1`, row.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRunner(guarded, newRunner("sub-runner-owner")); !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("create for a deactivated owner = %v, want ErrIdentityDeactivated", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM runners WHERE owner = 'sub-runner-owner'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("runners of the owner = %d, %v; want 1 (the refused insert left no row)", n, err)
	}
	if _, err := st.CreateRunner(ctx, newRunner("sub-runner-owner")); err != nil {
		t.Fatalf("create with no guard on the context: %v", err)
	}
}
