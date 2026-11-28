// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// The SCIM list finds people by the by-id read's rule: under an issuer that serves two tenants, a filter
// never returns the other tenant's person, however its userName, externalId or email matches, and that
// person's rows are dropped before the list limit, so they cannot crowd this tenant's people out.
func TestSCIMList_KeepsToTheConfiguredTenant(t *testing.T) {
	e := newSCIMEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	const (
		homeOID     = "aaaaaaaa-0000-4000-8000-000000000001"
		foreignOID  = "bbbbbbbb-0000-4000-8000-000000000002"
		untenantOID = "cccccccc-0000-4000-8000-000000000003"
		shared      = "shared@corp.example"
	)
	seed := func(tenant, oid, userName, email string) store.PrincipalIdentity {
		t.Helper()
		row, _, err := e.st.CreateScimIdentity(ctx, e.issuer, tenant, oid, store.IdentityUpdate{
			ExternalID: oid, UserName: userName, Emails: []string{email, shared}, PrimaryEmail: email,
		}, now)
		if err != nil {
			t.Fatalf("seed %s: %v", userName, err)
		}
		return row
	}
	home := seed(e.tenant, homeOID, "home.user", "home@corp.example")
	foreign := seed(sweepOtherTenant, foreignOID, "foreign.user", "foreign@corp.example")
	untenanted := seed("", untenantOID, "untenanted.user", "untenanted@corp.example")

	type listed struct {
		TotalResults int `json:"totalResults"`
		StartIndex   int `json:"startIndex"`
		ItemsPerPage int `json:"itemsPerPage"`
		Resources    []struct {
			ID     string `json:"id"`
			Active bool   `json:"active"`
		} `json:"Resources"`
	}
	list := func(filter string) (listed, []string) {
		t.Helper()
		w := e.scim(e.a, http.MethodGet, "/scim/v2/Users?filter="+url.QueryEscape(filter), "")
		if w.Code != http.StatusOK {
			t.Fatalf("list %s = %d %s", filter, w.Code, w.Body.String())
		}
		var l listed
		if err := json.Unmarshal(w.Body.Bytes(), &l); err != nil {
			t.Fatalf("decode list %s: %v: %s", filter, err, w.Body.String())
		}
		ids := make([]string, 0, len(l.Resources))
		for _, r := range l.Resources {
			ids = append(ids, r.ID)
		}
		if l.TotalResults != len(ids) || l.ItemsPerPage != len(ids) || l.StartIndex != 1 {
			t.Errorf("list %s: totalResults %d, itemsPerPage %d, startIndex %d over %d resources", filter,
				l.TotalResults, l.ItemsPerPage, l.StartIndex, len(ids))
		}
		return l, ids
	}

	for _, c := range []struct {
		filter string
		want   []string
	}{
		{`userName eq "home.user"`, []string{home.ID.String()}},
		{`externalId eq "` + homeOID + `"`, []string{home.ID.String()}},
		{`emails.value eq "home@corp.example"`, []string{home.ID.String()}},
		{`userName eq "untenanted.user"`, []string{untenanted.ID.String()}},
		{`userName eq "foreign.user"`, nil},
		{`externalId eq "` + foreignOID + `"`, nil},
		{`emails.value eq "foreign@corp.example"`, nil},
		{`emails.value eq "` + shared + `"`, []string{home.ID.String(), untenanted.ID.String()}},
		{`userName eq "` + shared + `"`, []string{home.ID.String(), untenanted.ID.String()}},
	} {
		_, got := list(c.filter)
		slices.Sort(got)
		want := slices.Clone(c.want)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("list %s = %v, want %v", c.filter, got, want)
		}
		if slices.Contains(got, foreign.ID.String()) {
			t.Errorf("list %s returned the other tenant's person", c.filter)
		}
	}

	for _, c := range []struct {
		name string
		id   string
		want int
	}{
		{"this tenant's person", home.ID.String(), http.StatusOK},
		{"a person with no tenant recorded", untenanted.ID.String(), http.StatusOK},
		{"the other tenant's person", foreign.ID.String(), http.StatusNotFound},
	} {
		if w := e.scim(e.a, http.MethodGet, "/scim/v2/Users/"+c.id, ""); w.Code != c.want {
			t.Errorf("read %s = %d, want %d", c.name, w.Code, c.want)
		}
	}

	// A full page of the other tenant's people, older than anyone here, all under one address: the list
	// still returns this tenant's one person with it, not an empty page cut by the limit.
	const crowd = "crowd@corp.example"
	if _, err := e.pool.Exec(ctx, `INSERT INTO principal_identities (issuer, tenant_id, object_id, email_lower, created_at)
		SELECT $1, $2, 'crowd-' || g, $3, now() - interval '1 day' FROM generate_series(1, $4::int) g`,
		e.issuer, sweepOtherTenant, crowd, scimListLimit); err != nil {
		t.Fatal(err)
	}
	mine := seed(e.tenant, "dddddddd-0000-4000-8000-000000000004", "crowd.home", crowd)
	if l, got := list(`emails.value eq "` + crowd + `"`); !slices.Equal(got, []string{mine.ID.String()}) || !l.Resources[0].Active {
		t.Errorf("list of the crowded address = %v, want only %s, active", got, mine.ID)
	}
}
