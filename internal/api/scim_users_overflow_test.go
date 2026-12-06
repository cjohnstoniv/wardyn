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
