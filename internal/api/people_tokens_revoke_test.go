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
// person's alone, writes one token.revoke row per token and then one token.revoke_all row, and a second call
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
	if got.Principal != "sub-leaver" || !slices.Equal(got.Revoked, want) || got.RevokedCount != 2 || got.AlreadyRevokedCount != 1 || got.LiveAfter == nil || *got.LiveAfter != 0 {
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
	if last := h.audit.snapshot(); len(last) == 0 || last[len(last)-1].Action != "token.revoke_all" {
		t.Errorf("the token.revoke_all row is not written after the token.revoke rows: %+v", last)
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

// concurrentRevokeStore stands in for a revoke by someone else between the list and this call's revoke of
// raced: it revokes the row first, so the store answers ErrNotFound for it.
type concurrentRevokeStore struct {
	*tokenMemStore
	raced uuid.UUID
}

func (s *concurrentRevokeStore) RevokeAPIToken(ctx context.Context, id uuid.UUID, principal string, now time.Time) (types.APIToken, error) {
	if id == s.raced {
		if _, err := s.tokenMemStore.RevokeAPIToken(ctx, id, "", now); err != nil {
			return types.APIToken{}, err
		}
	}
	return s.tokenMemStore.RevokeAPIToken(ctx, id, principal, now)
}

// A token revoked by someone else meanwhile (the store's ErrNotFound) counts as already revoked, not as
// revoked by this call, and the call still answers 200 with none left live.
func TestRevokePersonAPITokens_ConcurrentRevokeCountsAsAlreadyRevoked(t *testing.T) {
	h := newHarness(t)
	st := &concurrentRevokeStore{tokenMemStore: newTokenMemStore()}
	cfg := baseTestConfig(h, st)
	cfg.OIDC = &oidc.Authenticator{}
	st.raced = seedToken(st.tokenMemStore, "sub-leaver", nil)
	mine := seedToken(st.tokenMemStore, "sub-leaver", nil)
	w := doSSO(t, New(cfg), http.MethodPost, "/api/v1/people/sub-leaver/tokens/revoke", ssoSession(t, tokenAdminSub, tokenAdminEmail, oidc.RoleAdmin), "")
	got := decodeRevokeAll(t, w.Body.Bytes())
	if w.Code != http.StatusOK || !slices.Equal(got.Revoked, []uuid.UUID{mine}) || got.RevokedCount != 1 || got.AlreadyRevokedCount != 1 ||
		got.LiveAfter == nil || *got.LiveAfter != 0 {
		t.Fatalf("answer = %d %s, want 200, only %s revoked, 1 already revoked, 0 live", w.Code, w.Body, mine)
	}
	if n := len(auditActions(h, "token.revoke")); n != 1 {
		t.Errorf("token.revoke rows = %d, want 1: the raced token was not revoked by this call", n)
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

// A store error part way stops the call: 500 token_revoke_unfinished, the body listing the one token revoked
// and no live_after (nothing was read back), its token.revoke row written and one failure token.revoke_all row.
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
	if len(got.Revoked) != 1 || st.byID[got.Revoked[0]].RevokedAt == nil || got.RevokedCount != 1 || strings.Contains(w.Body.String(), `"live_after"`) {
		t.Fatalf("partial answer = %s, want the one revoked id and no live_after", w.Body)
	}
	if strings.Contains(w.Body.String(), "store down") {
		t.Errorf("the 500 carries the store's error text: %s", w.Body)
	}
	sum := auditActions(h, "token.revoke_all")
	if n := len(auditActions(h, "token.revoke")); n != 1 || len(sum) != 1 || sum[0].Outcome != "failure" || !strings.Contains(string(sum[0].Data), `"revoked_count":1`) {
		t.Errorf("audit rows = %d token.revoke, token.revoke_all %+v; want 1 and one failure row counting 1", n, sum)
	}
}

// readBackStore fails or misreports the list after the revokes: fail makes the second read of the leaver's
// tokens an error, and keepLive makes the revoke answer success without revoking.
type readBackStore struct {
	*tokenMemStore
	fail, keepLive bool
	reads          int
}

func (s *readBackStore) ListAPITokensByPrincipal(ctx context.Context, principal string) ([]types.APIToken, error) {
	if principal == "sub-leaver" {
		s.reads++
	}
	if s.fail && s.reads > 1 {
		return nil, errors.New("store down")
	}
	return s.tokenMemStore.ListAPITokensByPrincipal(ctx, principal)
}

func (s *readBackStore) RevokeAPIToken(ctx context.Context, id uuid.UUID, principal string, now time.Time) (types.APIToken, error) {
	if s.keepLive {
		return s.byID[id], nil
	}
	return s.tokenMemStore.RevokeAPIToken(ctx, id, principal, now)
}

// A read-back that fails answers 500 with no live_after; one that finds a token still live answers 500 with
// its count. Each writes one failure token.revoke_all row.
func TestRevokePersonAPITokens_ReadBackDecidesTheAnswer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		st        *readBackStore
		wantField string
	}{
		{"read-back fails", &readBackStore{tokenMemStore: newTokenMemStore(), fail: true}, ""},
		{"a token stays live", &readBackStore{tokenMemStore: newTokenMemStore(), keepLive: true}, `"live_after":1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			cfg := baseTestConfig(h, tc.st)
			cfg.OIDC = &oidc.Authenticator{}
			seedToken(tc.st.tokenMemStore, "sub-leaver", nil)
			w := doSSO(t, New(cfg), http.MethodPost, "/api/v1/people/sub-leaver/tokens/revoke", ssoSession(t, tokenAdminSub, tokenAdminEmail, oidc.RoleAdmin), "")
			body := w.Body.String()
			if w.Code != http.StatusInternalServerError || !strings.Contains(body, reasonTokenRevokeUnfinished) ||
				(tc.wantField == "") == strings.Contains(body, `"live_after"`) || (tc.wantField != "" && !strings.Contains(body, tc.wantField)) {
				t.Fatalf("answer = %d %s, want 500 %s with live_after %q", w.Code, body, reasonTokenRevokeUnfinished, tc.wantField)
			}
			if sum := auditActions(h, "token.revoke_all"); len(sum) != 1 || sum[0].Outcome != "failure" {
				t.Errorf("token.revoke_all rows = %+v, want one failure", sum)
			}
		})
	}
}
