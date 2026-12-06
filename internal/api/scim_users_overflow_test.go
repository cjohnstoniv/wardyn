// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/scim"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// A filter that selects as many users as the cap answers all of them with a totalResults that matches; one that
// selects more answers tooMany, never a list cut at the cap that claims to be the whole set.
func TestSCIMUsersFilter_CapAndOverflow(t *testing.T) {
	for _, c := range []struct {
		n       int
		tooMany bool
	}{{scimListLimit, false}, {scimListLimit + 1, true}} {
		t.Run(fmt.Sprintf("%d users", c.n), func(t *testing.T) {
			st := newSCIMCovStore()
			for i := range c.n {
				st.addIdentity(store.PrincipalIdentity{Issuer: scimCovIssuer, TenantID: scimCovTenant, ObjectID: fmt.Sprintf("oid-%03d", i), EmailLower: "crowd@corp.example"})
			}
			e := newSCIMCovEnv(t, st)
			w := e.scim(http.MethodGet, "/scim/v2/Users?filter="+url.QueryEscape(`emails.value eq "crowd@corp.example"`), "")
			if c.tooMany {
				scimCovWantError(t, w, http.StatusBadRequest, scim.TypeTooMany)
				return
			}
			list := scimCovDecode[struct {
				TotalResults int           `json:"totalResults"`
				Resources    []scimCovUser `json:"Resources"`
			}](t, w)
			if w.Code != http.StatusOK || list.TotalResults != c.n || len(list.Resources) != c.n {
				t.Errorf("%d users: %d, totalResults %d, %d resources; want 200 with all of them", c.n, w.Code, list.TotalResults, len(list.Resources))
			}
		})
	}
}

// The cap counts only the users the issuer and tenant rules select: a crowd of the other tenant's or another
// issuer's people under the same address neither fills the cap nor turns this tenant's one match into tooMany.
func TestSCIMUsersFilter_CapCountsOnlyThisIssuerAndTenant(t *testing.T) {
	const crowd = "crowd@corp.example"
	st := newSCIMCovStore()
	for i := range scimListLimit + 1 {
		st.addIdentity(store.PrincipalIdentity{Issuer: scimCovIssuer, TenantID: "other-tenant", ObjectID: fmt.Sprintf("other-tenant-%03d", i), EmailLower: crowd})
		st.addIdentity(store.PrincipalIdentity{Issuer: "https://other.example", TenantID: scimCovTenant, ObjectID: fmt.Sprintf("other-issuer-%03d", i), EmailLower: crowd})
	}
	mine := st.addIdentity(store.PrincipalIdentity{Issuer: scimCovIssuer, TenantID: scimCovTenant, ObjectID: "mine", EmailLower: crowd})
	e := newSCIMCovEnv(t, st)
	w := e.scim(http.MethodGet, "/scim/v2/Users?filter="+url.QueryEscape(`emails.value eq "`+crowd+`"`), "")
	list := scimCovDecode[struct {
		TotalResults int           `json:"totalResults"`
		Resources    []scimCovUser `json:"Resources"`
	}](t, w)
	if w.Code != http.StatusOK || list.TotalResults != 1 || len(list.Resources) != 1 || list.Resources[0].ID != mine.ID.String() {
		t.Errorf("list = %d %s, want 200 with only this tenant's person", w.Code, w.Body)
	}
}
