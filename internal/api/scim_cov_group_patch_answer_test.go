// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestSCIMCovPatchGroupAnswers204WhenTheCommittedMembersCannotBeRead(t *testing.T) {
	t.Run("a PATCH whose change committed answers 204", func(t *testing.T) {
		st := newSCIMCovStore()
		pat := scimCovPerson(st, "sub-p")
		g := st.addGroup(scimCovGroupExternal, "Engineering")
		e := newSCIMCovEnv(t, st)
		path := "/scim/v2/Groups/" + g.ID.String()

		st.failAfter("ScimGroupMembers", errors.New("members read down"), 0)
		w := e.scim(http.MethodPatch, path, scimCovPatch(scimCovGroupAdd(pat.ID.String())))
		if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
			t.Fatalf("PATCH = %d %q, want 204 with an empty body: the add had committed", w.Code, w.Body.String())
		}
		if members := st.groupMembers(g.ID); !slices.Equal(members, []uuid.UUID{pat.ID}) {
			t.Errorf("stored members = %v, want the add kept", members)
		}
	})
	t.Run("a GET with the same read failing still answers 500", func(t *testing.T) {
		st := newSCIMCovStore()
		g := st.addGroup(scimCovGroupExternal, "Engineering")
		e := newSCIMCovEnv(t, st)

		st.failAfter("ScimGroupMembers", errors.New("members read down"), 0)
		w := e.scim(http.MethodGet, "/scim/v2/Groups/"+g.ID.String(), "")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("GET = %d %s, want 500", w.Code, w.Body.String())
		}
	})
}
