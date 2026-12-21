// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// seedToken stores one token of principal directly, revoked when revokedAt is set.
func seedToken(st *tokenMemStore, principal string, revokedAt *time.Time) uuid.UUID {
	st.mu.Lock()
	defer st.mu.Unlock()
	id := uuid.New()
	st.byID[id] = types.APIToken{ID: id, Principal: principal, Name: "t-" + id.String()[:8], RevokedAt: revokedAt}
	return id
}

func decodeRevokeAll(t *testing.T, body []byte) revokePersonAPITokensResponse {
	t.Helper()
	var out revokePersonAPITokensResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return out
}

// Revoking every token of one person revokes their live ones, counts the one already revoked, leaves another
// person's alone, writes one token.revoke row per token and one token.revoke_all row, and a second call
// revokes nothing.
func TestRevokePersonAPITokens_RevokesEveryLiveTokenOnce(t *testing.T) {
	srv, st, h := apiTokenTestServer(t)
	admin := ssoSession(t, tokenAdminSub, tokenAdminEmail, oidc.RoleAdmin)
	earlier := time.Now().Add(-time.Hour).UTC()
	a, b := seedToken(st, "sub-leaver", nil), seedToken(st, "sub-leaver", nil)
	seedToken(st, "sub-leaver", &earlier)
	other := seedToken(st, "sub-stayer", nil)

	w := doSSO(t, srv, http.MethodPost, "/api/v1/people/sub-leaver/tokens/revoke", admin, `{"reason":"left the company"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("revoke all = %d %s, want 200", w.Code, w.Body)
	}
	got := decodeRevokeAll(t, w.Body.Bytes())
	slices.SortFunc(got.Revoked, func(x, y uuid.UUID) int { return strings.Compare(x.String(), y.String()) })
	want := []uuid.UUID{a, b}
	slices.SortFunc(want, func(x, y uuid.UUID) int { return strings.Compare(x.String(), y.String()) })
	if got.Principal != "sub-leaver" || !slices.Equal(got.Revoked, want) || got.RevokedCount != 2 || got.AlreadyRevokedCount != 1 || got.LiveAfter != 0 {
		t.Fatalf("revoke all = %+v, want %v revoked, 1 already revoked, 0 live", got, want)
	}
	if st.byID[other].RevokedAt != nil {
		t.Errorf("another person's token was revoked")
	}
	if rows := auditActions(h, "token.revoke"); len(rows) != 2 || !strings.Contains(string(rows[0].Data), `"principal":"sub-leaver"`) {
		t.Errorf("token.revoke rows = %+v, want 2 naming the owner", rows)
	}
	sum := auditActions(h, "token.revoke_all")
	if len(sum) != 1 || sum[0].Target != "sub-leaver" || sum[0].Outcome != "success" ||
		!strings.Contains(string(sum[0].Data), `"revoked_count":2`) || !strings.Contains(string(sum[0].Data), `"already_revoked_count":1`) ||
		!strings.Contains(string(sum[0].Data), `"reason":"left the company"`) {
		t.Errorf("token.revoke_all rows = %+v", sum)
	}

	w = doSSO(t, srv, http.MethodPost, "/api/v1/people/sub-leaver/tokens/revoke", admin, "")
	if again := decodeRevokeAll(t, w.Body.Bytes()); w.Code != http.StatusOK || len(again.Revoked) != 0 || again.Revoked == nil || again.RevokedCount != 0 || again.AlreadyRevokedCount != 3 {
		t.Fatalf("second call = %d %s, want 200, revoked [] and 3 already revoked", w.Code, w.Body)
	}
	if n := len(auditActions(h, "token.revoke")); n != 2 {
		t.Errorf("token.revoke rows after the second call = %d, want still 2", n)
	}
}

// A principal with no tokens answers 200 with zeros, as its GET answers [].
func TestRevokePersonAPITokens_UnknownPrincipalAnswersZeros(t *testing.T) {
	srv, _, _ := apiTokenTestServer(t)
	sec := ssoSession(t, "sub-sec", "sec@corp.example", oidc.RoleSecurityAdmin)
	w := doSSO(t, srv, http.MethodPost, "/api/v1/people/nobody/tokens/revoke", sec, "")
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"principal":"nobody","revoked":[],"revoked_count":0,"already_revoked_count":0,"live_after":0}` {
		t.Fatalf("unknown principal = %d %s", w.Code, w.Body)
	}
}

// A member is refused by the tier, a person's audit subject by the reserved-name check, and a reason
// longer than the bound by the body check; none of them revokes anything.
func TestRevokePersonAPITokens_Refusals(t *testing.T) {
	srv, st, _ := apiTokenTestServer(t)
	id := seedToken(st, "sub-leaver", nil)
	member := ssoSession(t, tokenMemberSub, tokenMemberMail, oidc.RoleUser)
	admin := ssoSession(t, tokenAdminSub, tokenAdminEmail, oidc.RoleAdmin)
	if w := doSSO(t, srv, http.MethodPost, "/api/v1/people/sub-leaver/tokens/revoke", member, ""); w.Code != http.StatusForbidden {
		t.Errorf("member = %d %s, want 403", w.Code, w.Body)
	}
	w := doSSO(t, srv, http.MethodPost, "/api/v1/people/subject:abc/tokens/revoke", admin, "")
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), reasonReservedPrincipal) {
		t.Errorf("audit subject = %d %s, want 422 %s", w.Code, w.Body, reasonReservedPrincipal)
	}
	w = doSSO(t, srv, http.MethodPost, "/api/v1/people/sub-leaver/tokens/revoke", admin, `{"reason":"`+strings.Repeat("x", maxGovernanceRejectReasonLen+1)+`"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), reasonInvalidRequestBody) {
		t.Errorf("long reason = %d %s, want 400 %s", w.Code, w.Body, reasonInvalidRequestBody)
	}
	if st.byID[id].RevokedAt != nil {
		t.Errorf("a refused call revoked a token")
	}
}

// revokeFailStore fails the revoke after ok successful ones.
type revokeFailStore struct {
	*tokenMemStore
	ok int
}

func (s *revokeFailStore) RevokeAPIToken(ctx context.Context, id uuid.UUID, principal string, now time.Time) (types.APIToken, error) {
	if s.ok == 0 {
		return types.APIToken{}, errors.New("store down")
	}
	s.ok--
	return s.tokenMemStore.RevokeAPIToken(ctx, id, principal, now)
}

// A store error part way stops the call: 500 token_revoke_unfinished, the body listing the one token revoked,
// its token.revoke row written and no token.revoke_all row.
func TestRevokePersonAPITokens_StoreErrorIsUnfinished(t *testing.T) {
	h := newHarness(t)
	st := &revokeFailStore{tokenMemStore: newTokenMemStore(), ok: 1}
	cfg := baseTestConfig(h, st)
	cfg.OIDC = &oidc.Authenticator{}
	srv := New(cfg)
	for range 3 {
		seedToken(st.tokenMemStore, "sub-leaver", nil)
	}
	w := doSSO(t, srv, http.MethodPost, "/api/v1/people/sub-leaver/tokens/revoke", ssoSession(t, tokenAdminSub, tokenAdminEmail, oidc.RoleAdmin), "")
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"reason":"`+reasonTokenRevokeUnfinished+`"`) {
		t.Fatalf("store error = %d %s, want 500 %s", w.Code, w.Body, reasonTokenRevokeUnfinished)
	}
	got := decodeRevokeAll(t, w.Body.Bytes())
	if len(got.Revoked) != 1 || st.byID[got.Revoked[0]].RevokedAt == nil || got.LiveAfter != 2 {
		t.Fatalf("partial answer = %+v, want the one revoked id and 2 live", got)
	}
	if strings.Contains(w.Body.String(), "store down") {
		t.Errorf("the 500 carries the store's error text: %s", w.Body)
	}
	if n, m := len(auditActions(h, "token.revoke")), len(auditActions(h, "token.revoke_all")); n != 1 || m != 0 {
		t.Errorf("audit rows = %d token.revoke, %d token.revoke_all; want 1 and 0", n, m)
	}
}
