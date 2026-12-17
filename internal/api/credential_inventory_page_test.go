// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestCredentialInventoryPagesRowsAndKeepsFleetCounts: the inventory serves its rows a page at a time by
// ?limit=&offset=, a row past the first page is read on a later one, each row once, X-Wardyn-Truncated
// says another page follows, and the counts are the whole fleet's on every page.
func TestCredentialInventoryPagesRowsAndKeepsFleetCounts(t *testing.T) {
	added := time.Now().UTC().Truncate(time.Second)
	gw := types.ModelProvider{ID: "gw", UID: "uid-gw", Name: "Gateway", Kind: types.ModelProviderAnthropicAPIKey}
	st := &miscCovInvStore{sc: types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{gw}}}}
	sec := &miscCovMetaSecrets{}
	for _, owner := range []string{"sub-a", "sub-b", "sub-c", "sub-d", "sub-e"} {
		sec.everywhere = append(sec.everywhere, secretstore.Meta{Name: providerCredentialName(gw), Owner: owner, Store: "pg", AddedAt: added})
	}
	srv := miscCovInventoryServer(t, st, sec)

	var seen []string
	for offset, wantRows := 0, []int{2, 2, 1}; len(wantRows) > 0; offset, wantRows = offset+2, wantRows[1:] {
		w := do(t, srv, http.MethodGet, miscCovInventoryPath+"?limit=2&offset="+strconv.Itoa(offset), adminToken, "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET offset %d = %d %s", offset, w.Code, w.Body)
		}
		var inv credentialInventory
		if err := json.Unmarshal(w.Body.Bytes(), &inv); err != nil {
			t.Fatal(err)
		}
		if len(inv.Credentials) != wantRows[0] {
			t.Fatalf("offset %d holds %d rows, want %d", offset, len(inv.Credentials), wantRows[0])
		}
		if truncated := w.Header().Get("X-Wardyn-Truncated") == "true"; truncated != (len(wantRows) > 1) {
			t.Errorf("offset %d: X-Wardyn-Truncated = %v, want %v", offset, truncated, len(wantRows) > 1)
		}
		if inv.Counts.People != 5 || inv.Counts.Credentials != 5 || inv.Counts.ByProvider["gw"] != 5 {
			t.Errorf("offset %d: counts = %+v, want the fleet's 5 people, 5 credentials, gw 5", offset, inv.Counts)
		}
		for _, r := range inv.Credentials {
			seen = append(seen, r.Person)
		}
	}
	if len(seen) != 5 || seen[0] != "sub-a" || seen[4] != "sub-e" {
		t.Errorf("pages read %v, want sub-a..sub-e each once", seen)
	}
	if last := sec.askedPages[len(sec.askedPages)-1]; last != [2]int{3, 4} {
		t.Errorf("the store was asked for (limit, offset) %v, want one row past the page: [3 4]", last)
	}

	w := do(t, srv, http.MethodGet, miscCovInventoryPath+"?limit=x", adminToken, "")
	if w.Code != http.StatusBadRequest || errorReason(w) != reasonInvalidLimitParam {
		t.Errorf("a bad limit = %d %s, want 400 %s", w.Code, errorReason(w), reasonInvalidLimitParam)
	}
}
