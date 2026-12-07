// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_ServiceTokenSoonestExpiry: the soonest expiry covers only live API tokens of service identities. A token with
// no expiry, a revoked one, a person's token and a retired identity's token never count.
func TestPG_ServiceTokenSoonestExpiry(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	const sponsor = "sub-expiry-sponsor"
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: sponsor, Issuer: "https://issuer.test", Email: sponsor + "@corp.example"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ServiceTokenSoonestExpiry(ctx); err != nil || got != nil {
		t.Fatalf("no tokens = %v, %v; want nil", got, err)
	}
	for _, name := range []string{"bot-a", "bot-retired"} {
		if _, err := st.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: name, Sponsor: sponsor, UserType: types.UserTypeStandard, CreatedBy: sponsor}); err != nil {
			t.Fatal(err)
		}
	}
	mint := func(name string, lifetime *time.Duration) types.APIToken {
		t.Helper()
		tok := types.APIToken{ID: uuid.New(), Principal: types.ServicePrincipalPrefix + name, Role: "user", UserType: types.UserTypeStandard, Name: "ci"}
		if lifetime != nil {
			exp := time.Now().UTC().Add(*lifetime)
			tok.ExpiresAt = &exp
		}
		out, err := st.CreateServiceToken(ctx, name, sponsor, 20, tok, "wdn_"+uuid.NewString())
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	day := func(n int) *time.Duration { d := time.Duration(n) * 24 * time.Hour; return &d }
	mint("bot-a", nil)
	mint("bot-retired", day(1))
	if _, err := st.RetireServiceIdentity(ctx, "bot-retired", "admin"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ServiceTokenSoonestExpiry(ctx); err != nil || got != nil {
		t.Fatalf("only a no-expiry token and a retired identity's token = %v, %v; want nil", got, err)
	}
	mint("bot-a", day(40))
	three := mint("bot-a", day(3))
	revoked := mint("bot-a", day(2))
	if _, err := st.RevokeAPIToken(ctx, revoked.ID, "", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	person := types.APIToken{ID: uuid.New(), Principal: "alice-" + uuid.NewString(), Role: "user", UserType: "standard", GroupsTruncated: new(bool), Name: "ci"}
	exp := time.Now().UTC().Add(time.Hour)
	person.ExpiresAt = &exp
	if _, err := st.CreateAPIToken(ctx, person, "wdn_"+uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	got, err := st.ServiceTokenSoonestExpiry(ctx)
	if err != nil || got == nil {
		t.Fatalf("soonest = %v, %v; want the 3-day token", got, err)
	}
	if !got.Equal(*three.ExpiresAt) {
		t.Errorf("soonest = %v, want %v (the 3-day token)", got, three.ExpiresAt)
	}
}
