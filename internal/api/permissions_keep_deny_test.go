// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// keepDenyStore is capStore with a grant write that flips on conflict, as PG's upsert does.
type keepDenyStore struct {
	*capStore
	upserts int
}

func (s *keepDenyStore) UpsertCapabilityGrant(_ context.Context, g types.CapabilityGrant) (types.CapabilityGrant, error) {
	s.upserts++
	for i, cur := range s.grants {
		if cur.SubjectType == g.SubjectType && cur.Subject == g.Subject && cur.Capability == g.Capability && cur.Value == g.Value {
			s.grants[i].Effect = g.Effect
			return s.grants[i], nil
		}
	}
	s.grants = append(s.grants, g)
	return g, nil
}

// An "Available to" add (keep_deny) never lifts a deny: it is refused 409 and the deny stays. Without keep_deny the
// write keeps its documented flip, and an allow or no row at all is written as before.
func TestKeepDeny_AnAddNeverTurnsADenyIntoAnAllow(t *testing.T) {
	deny := grant(types.CapabilitySubjectUser, "dana@example.com", capModelProvider, "corp", types.CapabilityDeny)
	post := func(t *testing.T, st *keepDenyStore, keep bool) *httptest.ResponseRecorder {
		t.Helper()
		body := `{"subject_type":"user","subject":"dana@example.com","capability":"model_provider","value":"corp","effect":"allow"`
		if keep {
			body += `,"keep_deny":true`
		}
		s := &Server{cfg: Config{Store: st}}
		w := httptest.NewRecorder()
		s.handleUpsertCapabilityGrant(w, httptest.NewRequest(http.MethodPost, "/api/v1/permissions/grants", strings.NewReader(body+"}")))
		return w
	}
	st := &keepDenyStore{capStore: &capStore{grants: []types.CapabilityGrant{deny}}}
	w := post(t, st, true)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonCapabilityGrantDenyHeld) || !strings.Contains(w.Body.String(), "Remove the deny on Permissions") {
		t.Fatalf("keep_deny over a deny: %d %s; want 409 %s", w.Code, w.Body.String(), reasonCapabilityGrantDenyHeld)
	}
	if st.upserts != 0 || st.grants[0].Effect != types.CapabilityDeny {
		t.Fatalf("the deny was written over: upserts=%d grants=%+v", st.upserts, st.grants)
	}

	// The helper's other legs: no row and an allow row are written; the flip without keep_deny is unchanged.
	ctx := context.Background()
	allow := types.CapabilityGrant{SubjectType: types.CapabilitySubjectUser, Subject: "dana@example.com", Capability: capModelProvider, Value: "corp", Effect: types.CapabilityAllow}
	empty := &keepDenyStore{capStore: &capStore{}}
	if _, err := (&Server{cfg: Config{Store: empty}}).upsertGrantKeepingDeny(ctx, allow, true); err != nil || empty.upserts != 1 {
		t.Fatalf("no row: err=%v upserts=%d", err, empty.upserts)
	}
	if _, err := (&Server{cfg: Config{Store: empty}}).upsertGrantKeepingDeny(ctx, allow, true); err != nil || empty.upserts != 2 {
		t.Fatalf("an allow row: err=%v upserts=%d", err, empty.upserts)
	}
	flip := &keepDenyStore{capStore: &capStore{grants: []types.CapabilityGrant{deny}}}
	if _, err := (&Server{cfg: Config{Store: flip}}).upsertGrantKeepingDeny(ctx, allow, false); err != nil || flip.grants[0].Effect != types.CapabilityAllow {
		t.Fatalf("without keep_deny the documented flip is gone: err=%v grants=%+v", err, flip.grants)
	}
	if _, err := (&Server{cfg: Config{Store: &keepDenyStore{capStore: &capStore{grants: []types.CapabilityGrant{deny}}}}}).upsertGrantKeepingDeny(ctx, allow, true); !errors.Is(err, store.ErrCapabilityDenyHeld) {
		t.Fatalf("keep_deny over a deny: err=%v", err)
	}
}
