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
