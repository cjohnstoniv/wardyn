// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sponsor_cap is off for a new identity, is stored and read back when set at create, and an update changes it
// (and only it) in either direction. Guarded by WARDYN_TEST_PG.
func TestPG_ServiceIdentitySponsorCapColumn(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "sub-s", Issuer: "https://issuer.test", Email: "s@corp.example"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	plain, err := st.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: "plain-bot", Sponsor: "sub-s", UserType: types.UserTypeStandard, CreatedBy: "seed"})
	if err != nil || plain.SponsorCap {
		t.Fatalf("create without the cap = %+v, %v, want sponsor_cap false", plain, err)
	}
	capped, err := st.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: "capped-bot", Sponsor: "sub-s", UserType: types.UserTypeStandard, SponsorCap: true, CreatedBy: "seed"})
	if err != nil || !capped.SponsorCap {
		t.Fatalf("create with the cap = %+v, %v, want sponsor_cap true", capped, err)
	}
	got, err := st.GetServiceIdentity(ctx, "capped-bot")
	if err != nil || !got.SponsorCap {
		t.Fatalf("read back = %+v, %v, want sponsor_cap true", got, err)
	}
	for _, on := range []bool{false, true} {
		on := on
		ch, err := st.UpdateServiceIdentity(ctx, "capped-bot", store.ServiceIdentityChange{SponsorCap: &on, By: "seed"})
		if err != nil || ch.After.SponsorCap != on || ch.Before.SponsorCap == on {
			t.Fatalf("update to %v = %+v, %v, want the flag flipped", on, ch, err)
		}
		if ch.After.Sponsor != "sub-s" || !ch.After.SponsorSince.Equal(ch.Before.SponsorSince) {
			t.Errorf("a cap change moved the sponsor: before %+v after %+v", ch.Before, ch.After)
		}
	}
	list, err := st.ListServiceIdentities(ctx, "", store.Page{Limit: 10})
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %d rows, %v", len(list), err)
	}
}

// The verified-email evidence belongs to the sign-in that proved it: a later write that moves signed_in_at
// without proving it, as an older replica's upsert does, leaves the record unverified, the email unchanged.
func TestPG_SignInEmailVerifiedLapsesOnAnOlderWriter(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	const who, email = "sub-verified", "verified@corp.example"
	if err := st.PutPrincipalSignInVerified(ctx, who, email, []string{"eng"}, []string{}, false, true); err != nil {
		t.Fatal(err)
	}
	rec, err := st.GetSignInRecord(ctx, who)
	if err != nil || !rec.EmailVerified {
		t.Fatalf("record after a verified sign-in = %+v, %v, want EmailVerified", rec, err)
	}
	// The upsert of the release before the evidence column: it updates email, groups, roles and signed_in_at
	// and never touches email_verified_at.
	if _, err := pool.Exec(ctx, `INSERT INTO principal_groups (principal, portal, email, groups, truncated, issued_at, roles)
		VALUES ($1, $2, $3, $4, $5, COALESCE($6::timestamptz, now()), $7)
		ON CONFLICT (principal, portal) DO UPDATE SET email = EXCLUDED.email, groups = EXCLUDED.groups,
			truncated = EXCLUDED.truncated, issued_at = EXCLUDED.issued_at, signed_in_at = now(),
			roles = CASE WHEN $8 THEN EXCLUDED.roles ELSE principal_groups.roles END
		WHERE $6::timestamptz IS NULL OR principal_groups.issued_at IS NULL OR principal_groups.issued_at <= EXCLUDED.issued_at`,
		who, "", email, []byte(`["eng"]`), false, nil, []byte(`[]`), true); err != nil {
		t.Fatal(err)
	}
	if rec, err = st.GetSignInRecord(ctx, who); err != nil || rec.EmailVerified || rec.Email != email {
		t.Errorf("record after an older writer = %+v, %v, want the same email and EmailVerified false", rec, err)
	}
	// A new verified sign-in proves it again; an unverified one clears it.
	if err := st.PutPrincipalSignInVerified(ctx, who, email, []string{"eng"}, []string{}, false, true); err != nil {
		t.Fatal(err)
	}
	if rec, err = st.GetSignInRecord(ctx, who); err != nil || !rec.EmailVerified {
		t.Errorf("record after a fresh verified sign-in = %+v, %v, want EmailVerified", rec, err)
	}
	if err := st.PutPrincipalSignInVerified(ctx, who, email, []string{"eng"}, []string{}, false, false); err != nil {
		t.Fatal(err)
	}
	if rec, err = st.GetSignInRecord(ctx, who); err != nil || rec.EmailVerified {
		t.Errorf("record after an unverified sign-in = %+v, %v, want EmailVerified false", rec, err)
	}
}

// Two sign-ins in separate transactions can carry equal timestamps: an older writer that lands second with the
// same signed_in_at must still leave the earlier evidence invalid.
func TestPG_SignInEmailVerifiedLapsesOnAnOlderWriterWithAnEqualTimestamp(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	const who, email = "sub-equal", "equal@corp.example"
	if err := st.PutPrincipalSignInVerified(ctx, who, email, []string{}, []string{}, false, true); err != nil {
		t.Fatal(err)
	}
	fixed := time.Now().Add(-24 * time.Hour).UTC().Truncate(time.Microsecond)
	if _, err := pool.Exec(ctx, `UPDATE principal_groups SET signed_in_at = $2, email_verified_at = $2 WHERE principal = $1`, who, fixed); err != nil {
		t.Fatal(err)
	}
	if rec, err := st.GetSignInRecord(ctx, who); err != nil || !rec.EmailVerified {
		t.Fatalf("setup: record with equal fixed times = %+v, %v, want EmailVerified", rec, err)
	}
	// An older writer's update moves signed_in_at to the very same value and does not write the evidence.
	if _, err := pool.Exec(ctx, `UPDATE principal_groups SET email = $2, signed_in_at = $3 WHERE principal = $1`, who, email, fixed); err != nil {
		t.Fatal(err)
	}
	if rec, err := st.GetSignInRecord(ctx, who); err != nil || rec.EmailVerified {
		t.Errorf("record after an older writer with an equal timestamp = %+v, %v, want EmailVerified false", rec, err)
	}
}
