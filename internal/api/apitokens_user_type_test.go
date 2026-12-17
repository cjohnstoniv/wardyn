// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestAPITokenCarriesTheMintingSessionUserType: a token is stamped with the
// user type of the session that minted it, and every request it authenticates
// publishes that stamp, never the built-in type and never nothing.
func TestAPITokenCarriesTheMintingSessionUserType(t *testing.T) {
	srv, st, h := apiTokenTestServer(t)
	sess := ssoSessionOfType(t, tokenMemberSub, tokenMemberMail, oidc.RoleUser, "portfolio-manager")
	raw, created := mintToken(t, srv, sess, "ci")

	if created.UserType != "portfolio-manager" {
		t.Errorf("minted user_type = %q, want the session's portfolio-manager", created.UserType)
	}
	if row := st.byID[created.ID]; row.UserType != "portfolio-manager" {
		t.Errorf("stored user_type = %q, want portfolio-manager", row.UserType)
	}
	var data map[string]any
	creates := auditActions(h, "token.create")
	if len(creates) != 1 || json.Unmarshal(creates[0].Data, &data) != nil || data["user_type"] != "portfolio-manager" {
		t.Errorf("token.create rows = %+v, want one naming user_type portfolio-manager", creates)
	}

	w := do(t, srv, http.MethodGet, "/api/v1/me", raw, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /me with the token = %d %s", w.Code, w.Body.String())
	}
	var me map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if ut, _ := me["user_type"].(map[string]any); ut["id"] != "portfolio-manager" {
		t.Errorf("/me user_type through the token = %v, want portfolio-manager — the token lane dropped the type", me["user_type"])
	}
}

// TestRoleMappingTypeChangeRevokesTokensCarryingTheOldType is the §7 rule
// (owner decision D8): a People-page edit that changes the type a value
// derives revokes every live token stamped with the OLD type that names the
// value, or whose group snapshot cannot say whether it does. Tokens on another
// type, and tokens that provably do not name the value, keep working.
func TestRoleMappingTypeChangeRevokesTokensCarryingTheOldType(t *testing.T) {
	const pmGroup = "pm-group"
	complete := false
	now := time.Now().UTC()
	fixture := func() []types.APIToken {
		tok := func(sub, userType string, groups []string) types.APIToken {
			tk := types.APIToken{ID: uuid.New(), Principal: sub, Email: sub + "@corp.example", Role: oidc.RoleUser,
				UserType: userType, Groups: groups, CreatedAt: now}
			if groups != nil {
				tk.GroupsTruncated = &complete
			}
			return tk
		}
		return []types.APIToken{
			tok("sub-alice", "portfolio-manager", []string{pmGroup}), // names the value, old type: revoked
			tok("sub-bob", "portfolio-manager", []string{"desk-b"}),  // old type, provably another group: kept
			tok("sub-carol", types.UserTypeStandard, []string{pmGroup}),
			tok("sub-dan", "portfolio-manager", nil), // unanswerable snapshot, old type: revoked
			tok("sub-erin", "analyst", nil),          // unanswerable, another type: kept
		}
	}
	newSrv := func(t *testing.T) (*Server, *roleMapTokenStore, uuid.UUID) {
		t.Helper()
		id := uuid.New()
		st := &roleMapTokenStore{toks: fixture()}
		st.rows = []types.RoleMapping{{ID: id, Value: pmGroup, Role: oidc.RoleUser, UserType: "portfolio-manager"}}
		st.userTypes = accessOrgTypes
		auth := newAccessAuth(t, map[string]string{"chart-admin": oidc.RoleAdmin}, oidc.RoleUser, nil, &st.roleMapStore)
		cfg := baseTestConfig(newHarness(t), st)
		cfg.OIDC = auth
		return New(cfg), st, id
	}
	assertRevoked := func(t *testing.T, st *roleMapTokenStore, want []string) {
		t.Helper()
		live := st.liveRoles()
		for _, p := range []string{"sub-alice", "sub-bob", "sub-carol", "sub-dan", "sub-erin"} {
			_, isLive := live[p]
			if revoked := slices.Contains(want, p); revoked == isLive {
				t.Errorf("%s live = %v, want revoked = %v (live set %v)", p, isLive, revoked, live)
			}
		}
	}
	tokensRevoked := func(t *testing.T, body []byte) int {
		t.Helper()
		var got struct {
			TokensRevoked int `json:"tokens_revoked"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		return got.TokensRevoked
	}

	t.Run("changing the row's type revokes the old type's tokens", func(t *testing.T) {
		srv, st, _ := newSrv(t)
		w := do(t, srv, http.MethodPost, "/api/v1/access/mappings", adminToken,
			`{"value":"`+pmGroup+`","role":"user","user_type":"analyst","acknowledge_access_change":true}`)
		if w.Code != http.StatusOK && w.Code != http.StatusCreated {
			t.Fatalf("upsert = %d %s", w.Code, w.Body.String())
		}
		assertRevoked(t, st, []string{"sub-alice", "sub-dan"})
		if n := tokensRevoked(t, w.Body.Bytes()); n != 2 {
			t.Errorf("tokens_revoked = %d, want 2", n)
		}
	})

	t.Run("deleting the row moves its people to the default type and revokes too", func(t *testing.T) {
		srv, st, id := newSrv(t)
		w := do(t, srv, http.MethodDelete, "/api/v1/access/mappings/"+id.String()+"?acknowledge_access_change=true", adminToken, "")
		if w.Code != http.StatusNoContent {
			t.Fatalf("delete = %d %s", w.Code, w.Body.String())
		}
		assertRevoked(t, st, []string{"sub-alice", "sub-dan"})
	})

	// A value with no row derives the default type, Standard user, so its
	// first type assignment retypes from standard — the type every token
	// minted before user types carries. A snapshot that cannot say whether it
	// names the value is revoked whoever holds it; one that provably names
	// another group is kept.
	t.Run("the first type assignment revokes unanswerable standard tokens", func(t *testing.T) {
		st := &roleMapTokenStore{toks: []types.APIToken{
			{ID: uuid.New(), Principal: "sub-legacy", Email: "sub-legacy@corp.example", Role: oidc.RoleUser,
				UserType: types.UserTypeStandard, CreatedAt: now},
			{ID: uuid.New(), Principal: "sub-modern", Email: "sub-modern@corp.example", Role: oidc.RoleUser,
				UserType: types.UserTypeStandard, Groups: []string{"desk-b"}, GroupsTruncated: &complete, CreatedAt: now},
		}}
		st.userTypes = accessOrgTypes
		cfg := baseTestConfig(newHarness(t), st)
		cfg.OIDC = newAccessAuth(t, map[string]string{"chart-admin": oidc.RoleAdmin}, oidc.RoleUser, nil, &st.roleMapStore)
		w := do(t, New(cfg), http.MethodPost, "/api/v1/access/mappings", adminToken,
			`{"value":"`+pmGroup+`","role":"user","user_type":"portfolio-manager","acknowledge_access_change":true}`)
		if w.Code != http.StatusCreated {
			t.Fatalf("upsert = %d %s", w.Code, w.Body.String())
		}
		live := st.liveRoles()
		if _, ok := live["sub-legacy"]; ok {
			t.Errorf("sub-legacy's token is live; a standard token with no group snapshot cannot prove it does not name %s", pmGroup)
		}
		if _, ok := live["sub-modern"]; !ok {
			t.Errorf("sub-modern's token was revoked; its snapshot names only desk-b")
		}
		if n := tokensRevoked(t, w.Body.Bytes()); n != 1 {
			t.Errorf("tokens_revoked = %d, want 1", n)
		}
	})

	t.Run("re-saving the same type revokes nothing", func(t *testing.T) {
		srv, st, _ := newSrv(t)
		w := do(t, srv, http.MethodPost, "/api/v1/access/mappings", adminToken,
			`{"value":"`+pmGroup+`","role":"user","user_type":"portfolio-manager","acknowledge_access_change":true}`)
		if w.Code != http.StatusOK && w.Code != http.StatusCreated {
			t.Fatalf("upsert = %d %s", w.Code, w.Body.String())
		}
		assertRevoked(t, st, nil)
	})
}

// A type edit retires the tokens that carry the old type and name the value, and only those: a lapsed token
// does not select its owner, and a person's token on another type keeps working beside a retired one.
func TestRoleMappingTypeChangeRetiresOnlyTheLiveTokensCarryingTheOldType(t *testing.T) {
	const pmGroup = "pm-group"
	complete := false
	now := time.Now().UTC()
	lapsed := now.Add(-time.Hour)
	tok := func(sub, userType string, expires *time.Time) types.APIToken {
		return types.APIToken{ID: uuid.New(), Principal: sub, Email: sub + "@corp.example", Role: oidc.RoleUser, UserType: userType,
			Groups: []string{pmGroup}, GroupsTruncated: &complete, CreatedAt: now, ExpiresAt: expires}
	}
	lapsedOld := tok("sub-alice", "portfolio-manager", &lapsed)
	aliceOther := tok("sub-alice", "analyst", nil)
	bobOld := tok("sub-bob", "portfolio-manager", nil)
	bobOther := tok("sub-bob", "analyst", nil)
	st := &roleMapTokenStore{toks: []types.APIToken{lapsedOld, aliceOther, bobOld, bobOther}}
	st.rows = []types.RoleMapping{{ID: uuid.New(), Value: pmGroup, Role: oidc.RoleUser, UserType: "portfolio-manager"}}
	st.userTypes = accessOrgTypes
	cfg := baseTestConfig(newHarness(t), st)
	cfg.OIDC = newAccessAuth(t, map[string]string{"chart-admin": oidc.RoleAdmin}, oidc.RoleUser, nil, &st.roleMapStore)

	w := do(t, New(cfg), http.MethodPost, "/api/v1/access/mappings", adminToken,
		`{"value":"`+pmGroup+`","role":"user","user_type":"analyst","acknowledge_access_change":true}`)
	if w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("upsert = %d %s", w.Code, w.Body.String())
	}
	revoked := map[uuid.UUID]bool{}
	for _, row := range st.toks {
		revoked[row.ID] = row.RevokedAt != nil
	}
	for name, c := range map[string]struct {
		id   uuid.UUID
		want bool
	}{
		"the lapsed old-type token (not selected)":               {lapsedOld.ID, false},
		"the live analyst token beside it":                       {aliceOther.ID, false},
		"the live old-type token that names the value":           {bobOld.ID, true},
		"the live analyst token beside the retired old-type one": {bobOther.ID, false},
	} {
		if revoked[c.id] != c.want {
			t.Errorf("%s: revoked = %v, want %v", name, revoked[c.id], c.want)
		}
	}
}
