// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestListTemplatesPagesTheVisibleRows: GET /templates serves the visible templates in name order a page at
// a time by ?limit=&offset=; a template the caller cannot read never takes a slot, a visible one past the
// first page is read on a later one, X-Wardyn-Truncated says another page follows, and the store is asked
// for one row past the page, so no more documents are read and decoded than the page and its lookahead.
func TestListTemplatesPagesTheVisibleRows(t *testing.T) {
	e := newTemplateEnv(t)
	other := types.TemplateOwner{Scope: types.TemplateScopePerson, Person: "zed"}
	e.seed(other, types.TemplateKindTemplate, "a-zeds-own", templateIntentEgress)
	for _, name := range []string{"t1", "t2", "t3", "t4", "t5"} {
		e.seed(types.TemplateOwner{Scope: types.TemplateScopeOrg}, types.TemplateKindTemplate, name, templateIntentEgress)
	}
	cookie := templateCookie(t, "alice", oidc.RoleUser, false, []string{}, false)

	var got []string
	for offset, wantMore := 0, []bool{true, true, false}; len(wantMore) > 0; offset, wantMore = offset+2, wantMore[1:] {
		w := doSSO(t, e.srv, http.MethodGet, "/api/v1/templates?limit=2&offset="+strconv.Itoa(offset), cookie, "")
		if w.Code != http.StatusOK {
			t.Fatalf("offset %d = %d %s", offset, w.Code, w.Body)
		}
		var list client.TemplateList
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Templates) > 2 {
			t.Fatalf("offset %d: a page of 2 holds %d templates", offset, len(list.Templates))
		}
		for _, s := range list.Templates {
			got = append(got, s.Name)
		}
		if more := w.Header().Get("X-Wardyn-Truncated") == "true"; more != wantMore[0] {
			t.Errorf("offset %d: X-Wardyn-Truncated = %v, want %v", offset, more, wantMore[0])
		}
		if want := (store.Page{Limit: 3, Offset: offset}); e.ts.lastListPage != want {
			t.Errorf("offset %d: the store was asked for %+v, want %+v", offset, e.ts.lastListPage, want)
		}
	}
	if want := []string{"t1", "t2", "t3", "t4", "t5"}; !slices.Equal(got, want) {
		t.Errorf("the pages read %v, want %v", got, want)
	}

	w := doSSO(t, e.srv, http.MethodGet, "/api/v1/templates?offset=-1", cookie, "")
	if w.Code != http.StatusBadRequest || errorReason(w) != reasonInvalidOffsetParam {
		t.Errorf("a bad offset = %d %s, want 400 %s", w.Code, errorReason(w), reasonInvalidOffsetParam)
	}
}
