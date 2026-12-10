// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mintRemovedBody is the refusal's body, byte for byte (#1477, ROLE-01): the
// approved console packet's wording, the same for every caller and subject.
const mintRemovedBody = `{"error":"No one can create a token that acts as another person. They sign in and create their own.","reason":"person_token_mint_removed"}`

// TestPeople_MintRouteRefusesEveryCaller is #1477's contract at the HTTP
// boundary: no role can mint a token that acts as another person. A security
// admin and a super admin are both refused with the same 403 and the same
// body, for a person who exists and for one who does not, and the refusal
// writes one denied audit row and no api_tokens row.
func TestPeople_MintRouteRefusesEveryCaller(t *testing.T) {
	h := newHarness(t)
	tokenRows := newTokenMemStore()
	st := &personMintFakeStore{unsupportedRunStore: unsupportedRunStore{Store: tokenRows}, people: map[string]types.Person{
		"synthetic-person": {Principal: "synthetic-person", Email: "person@corp.example"},
	}}
	cfg := baseTestConfig(h, st)
	cfg.OIDC = newAccessAuth(t, map[string]string{
		"sec@corp.example": oidc.RoleSecurityAdmin, "root@corp.example": oidc.RoleAdmin,
	}, oidc.RoleUser, nil, nil)
	srv := New(cfg)
	audit := func() (denied int, other int) {
		for _, ev := range h.audit.snapshot() {
			if ev.Action != "person.token.create" {
				continue
			}
			if ev.Outcome == "denied" {
				denied++
			} else {
				other++
			}
		}
		return
	}
	for _, c := range []struct {
		name string
		as   *http.Cookie
	}{
		{"security admin", accessSession(t, "sec", "sec@corp.example", oidc.RoleSecurityAdmin, []string{})},
		{"super admin", accessSession(t, "root", "root@corp.example", oidc.RoleAdmin, []string{})},
	} {
		t.Run(c.name, func(t *testing.T) {
			before, _ := audit()
			var bodies []string
			for _, target := range []string{"synthetic-person", "nobody-at-all"} {
				w := doSSO(t, srv, http.MethodPost, "/api/v1/people/"+target+"/tokens", c.as, `{"name":"x"}`)
				if w.Code != http.StatusForbidden || errorReason(w) != "person_token_mint_removed" {
					t.Fatalf("mint for %s: %d %s, want 403 person_token_mint_removed", target, w.Code, w.Body.String())
				}
				bodies = append(bodies, strings.TrimSpace(w.Body.String()))
			}
			if bodies[0] != bodies[1] || bodies[0] != mintRemovedBody {
				t.Fatalf("bodies differ between a known and an unknown person, or from the canon: %q", bodies)
			}
			if got, other := audit(); got-before != 2 || other != 0 {
				t.Errorf("denied rows added = %d, other rows = %d, want 2 and 0", got-before, other)
			}
		})
	}
	if n := len(tokenRows.byID); n != 0 {
		t.Fatalf("%d api_tokens rows exist after the refusals, want none", n)
	}
	// The denied row names the target and the reason, and the target is cut.
	long := strings.Repeat("a", 400)
	root := accessSession(t, "root", "root@corp.example", oidc.RoleAdmin, []string{})
	if w := doSSO(t, srv, http.MethodPost, "/api/v1/people/"+long+"/tokens", root, `{"name":"x"}`); w.Code != http.StatusForbidden {
		t.Fatalf("long target: %d", w.Code)
	}
	evs := h.audit.snapshot()
	last := evs[len(evs)-1]
	if last.Action != "person.token.create" || last.Outcome != "denied" || !strings.Contains(string(last.Data), `"reason":"person_token_mint_removed"`) ||
		strings.Contains(string(last.Data), long) || !strings.Contains(string(last.Data), strings.Repeat("a", 256)) {
		t.Errorf("last audit row = %+v data=%s, want denied, the reason, and the target cut to 256 bytes", last, last.Data)
	}
}

// TestPeople_MintRouteNoStoreGuardsStayFirst pins the order: the two no-store
// guards answer before the removal refusal, so an API-token caller keeps
// api_token_from_api_token and the admin token keeps mint_no_human, and a
// non-admin caller never reaches the handler (no row).
func TestPeople_MintRouteNoStoreGuardsStayFirst(t *testing.T) {
	h := newHarness(t)
	tokenRows := newTokenMemStore()
	st := &personMintFakeStore{unsupportedRunStore: unsupportedRunStore{Store: tokenRows}, people: map[string]types.Person{}}
	cfg := baseTestConfig(h, st)
	cfg.OIDC = newAccessAuth(t, map[string]string{"root@corp.example": oidc.RoleAdmin}, oidc.RoleUser, nil, nil)
	srv := New(cfg)
	root := accessSession(t, "root", "root@corp.example", oidc.RoleAdmin, []string{})
	tok, _ := mintToken(t, srv, root, "ci")
	for _, c := range []struct {
		name, bearer, reason string
	}{
		{"an API token", tok, "api_token_from_api_token"},
		{"the admin token", adminToken, "mint_no_human"},
	} {
		w := do(t, srv, http.MethodPost, "/api/v1/people/x/tokens", c.bearer, `{"name":"x"}`)
		if w.Code != http.StatusForbidden || errorReason(w) != c.reason {
			t.Errorf("%s: %d %s, want 403 %s", c.name, w.Code, w.Body.String(), c.reason)
		}
	}
	mem := accessSession(t, "mem", "mem@corp.example", oidc.RoleUser, []string{})
	if w := doSSO(t, srv, http.MethodPost, "/api/v1/people/x/tokens", mem, `{"name":"x"}`); w.Code != http.StatusForbidden || errorReason(w) == "person_token_mint_removed" {
		t.Errorf("member: %d %s, want the existing 403 from the route's tier", w.Code, w.Body.String())
	}
	for _, ev := range h.audit.snapshot() {
		if ev.Action == "person.token.create" {
			t.Errorf("a refused-before-the-handler call wrote %+v", ev)
		}
	}
}

// TestListAllAPITokens_MintedForOthersInventory pins the #1477 inventory: with
// ?minted_for_others=true GET /tokens lists only live tokens whose minter is
// someone other than their owner and that have not expired, never a plaintext; without the parameter the
// route answers exactly as before, and a person can still mint their own.
func TestListAllAPITokens_MintedForOthersInventory(t *testing.T) {
	h := newHarness(t)
	st := newTokenMemStore()
	cfg := baseTestConfig(h, st)
	cfg.OIDC = newAccessAuth(t, map[string]string{"sec@corp.example": oidc.RoleSecurityAdmin}, oidc.RoleUser, nil, nil)
	srv := New(cfg)
	sec := accessSession(t, "sec", "sec@corp.example", oidc.RoleSecurityAdmin, []string{})
	now := time.Now().UTC()
	var expiry *time.Time // the next seeded token's expires_at
	seed := func(principal, mintedBy string, revoked bool) types.APIToken {
		t.Helper()
		row := types.APIToken{ID: uuid.New(), Principal: principal, Role: oidc.RoleUser, Name: "n", MintedBy: mintedBy, CreatedAt: now, ExpiresAt: expiry}
		if revoked {
			row.RevokedAt = &now
		}
		created, err := st.CreateAPIToken(context.Background(), row, "wdn_"+uuid.NewString())
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	legacy := seed("pat", "admin-1", false)
	seed("pat", "admin-1", true) // revoked: gone from the inventory
	expiry = ptrTime(now.Add(-time.Hour))
	expired := seed("pat", "admin-1", false) // expired: gone from the inventory, as a revoked row is
	expiry = nil
	seed("pat", "pat", false) // self-minted: not for others
	seed("pat", "", false)    // owner-minted: not for others
	_, own := mintToken(t, srv, sec, "mine")

	w := doSSO(t, srv, http.MethodGet, "/api/v1/tokens?minted_for_others=true", sec, "")
	if w.Code != http.StatusOK {
		t.Fatalf("inventory: %d %s", w.Code, w.Body.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0]["id"] != legacy.ID.String() || rows[0]["minted_by"] != "admin-1" {
		t.Fatalf("inventory = %s, want exactly the live admin-minted token", w.Body.String())
	}
	if _, has := rows[0]["token"]; has {
		t.Errorf("inventory row carries a token: %v", rows[0])
	}
	if w := doSSO(t, srv, http.MethodGet, "/api/v1/tokens?minted_for_others=true&include_revoked=true", sec, ""); !strings.Contains(w.Body.String(), expired.ID.String()) {
		t.Errorf("include_revoked=true inventory = %s, want the expired token kept", w.Body.String())
	}
	if w := doSSO(t, srv, http.MethodGet, "/api/v1/tokens", sec, ""); !strings.Contains(w.Body.String(), own.ID.String()) || !strings.Contains(w.Body.String(), legacy.ID.String()) {
		t.Errorf("without the parameter the route lists everything, got %s", w.Body.String())
	}
}

// mintedForOthersStore answers the minted-for-others inventory in the store, and refuses the whole list.
type mintedForOthersStore struct {
	*tokenMemStore
	rows         []types.APIToken
	withFinished []bool
}

func (s *mintedForOthersStore) ListAPITokens(context.Context) ([]types.APIToken, error) {
	return nil, errors.New("every token in the deployment was read")
}

func (s *mintedForOthersStore) ListAPITokensMintedForOthers(_ context.Context, withFinished bool, _ time.Time) ([]types.APIToken, error) {
	s.withFinished = append(s.withFinished, withFinished)
	return s.rows, nil
}

// The minted-for-others inventory is the store's to filter: the route reads that list, with the
// finished tokens only when include_revoked asks, and never every token in the deployment.
func TestListAllAPITokens_MintedForOthersFilterRunsInTheStore(t *testing.T) {
	h := newHarness(t)
	row := types.APIToken{ID: uuid.New(), Principal: "pat", Role: oidc.RoleUser, Name: "n", MintedBy: "admin-1", CreatedAt: time.Now().UTC()}
	st := &mintedForOthersStore{tokenMemStore: newTokenMemStore(), rows: []types.APIToken{row}}
	cfg := baseTestConfig(h, st)
	cfg.OIDC = newAccessAuth(t, map[string]string{"sec@corp.example": oidc.RoleSecurityAdmin}, oidc.RoleUser, nil, nil)
	srv := New(cfg)
	sec := accessSession(t, "sec", "sec@corp.example", oidc.RoleSecurityAdmin, []string{})
	for _, q := range []string{"minted_for_others=true", "minted_for_others=true&include_revoked=true"} {
		w := doSSO(t, srv, http.MethodGet, "/api/v1/tokens?"+q, sec, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), row.ID.String()) {
			t.Fatalf("%s: %d %s, want the store's row", q, w.Code, w.Body.String())
		}
	}
	if !slices.Equal(st.withFinished, []bool{false, true}) {
		t.Errorf("finished tokens asked for as %v, want [false true]", st.withFinished)
	}
}

// ownerStatus is the owner check with a fixed answer per principal; one not named is live. cutAt holds a
// principal's revocation cutoff: a token of theirs made at or before it reads cut off, one made after it
// reads live, so the answer is per token, as the real check's is.
type ownerStatus struct {
	status map[string]oidc.SessionStatus
	cutAt  map[string]time.Time
}

func (ownerStatus) IsSessionRevoked(context.Context, string, string, time.Time) (bool, error) {
	return false, nil
}
func (ownerStatus) RevokeSub(context.Context, string) error { return nil }
func (ownerStatus) RevokeAll(context.Context) error         { return nil }
func (o ownerStatus) SessionStatus(_ context.Context, sub, _ string, iss oidc.Issue, _ int64) (oidc.SessionStatus, error) {
	if at, ok := o.cutAt[sub]; ok && !iss.At.After(at) {
		return oidc.SessionRevoked, nil
	}
	return o.status[sub], nil
}

// The admin-minted inventory is the "still work" list: a token authentication refuses for its owner is not
// in it, and with include_revoked it is listed with owner_refused. Each row's mark must equal what
// authentication answers for that token's own bearer, across every arm of the owner check: a deactivated
// owner, a cutoff (one owner, one token made before it and one after), a reserved principal and a stale
// role stamp.
func TestListAllAPITokens_MintedForOthersMarksWhatAuthenticationRefuses(t *testing.T) {
	h := newHarness(t)
	st := newTokenMemStore()
	cfg := baseTestConfig(h, st)
	cfg.OIDC = newAccessAuth(t, map[string]string{"sec@corp.example": oidc.RoleSecurityAdmin}, oidc.RoleUser, nil, nil)
	now := time.Now().UTC()
	cfg.SessionRevocations = ownerStatus{
		status: map[string]oidc.SessionStatus{"gone": oidc.SessionDeactivated},
		cutAt:  map[string]time.Time{"cut": now.Add(-time.Hour)},
	}
	cfg.RoleStampTTL = time.Hour
	srv := New(cfg)
	sec := accessSession(t, "sec", "sec@corp.example", oidc.RoleSecurityAdmin, []string{})
	raws := map[uuid.UUID]string{}
	seed := func(principal string, created, stamped time.Time) types.APIToken {
		t.Helper()
		raw := "wdn_" + uuid.NewString()
		row, err := st.CreateAPIToken(context.Background(), types.APIToken{ID: uuid.New(), Principal: principal, Role: oidc.RoleUser, Name: "n", MintedBy: "admin-1", CreatedAt: created, IdentityStampedAt: &stamped}, raw)
		if err != nil {
			t.Fatal(err)
		}
		raws[row.ID] = raw
		return row
	}
	live := seed("pat", now, now)
	cutAfter := seed("cut", now, now)
	refused := []types.APIToken{
		seed("gone", now, now),
		seed("cut", now.Add(-2*time.Hour), now),
		seed("device:kiosk", now, now),
		seed("stale", now, now.Add(-2*time.Hour)),
	}
	w := doSSO(t, srv, http.MethodGet, "/api/v1/tokens?minted_for_others=true", sec, "")
	var rows []types.APIToken
	if err := json.Unmarshal(w.Body.Bytes(), &rows); w.Code != http.StatusOK || err != nil || len(rows) != 2 {
		t.Fatalf("inventory = %d %s (%v), want only the two tokens that authenticate", w.Code, w.Body.String(), err)
	}
	for _, row := range rows {
		if row.ID != live.ID && row.ID != cutAfter.ID {
			t.Errorf("inventory lists the token of %s made %v, which authentication refuses", row.Principal, row.CreatedAt)
		}
	}
	w = doSSO(t, srv, http.MethodGet, "/api/v1/tokens?minted_for_others=true&include_revoked=true", sec, "")
	if err := json.Unmarshal(w.Body.Bytes(), &rows); w.Code != http.StatusOK || err != nil || len(rows) != 2+len(refused) {
		t.Fatalf("include_revoked inventory = %d %s (%v), want all six tokens", w.Code, w.Body.String(), err)
	}
	for _, row := range rows {
		var authenticated bool
		next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { authenticated = true })
		r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		r.Header.Set("Authorization", "Bearer "+raws[row.ID])
		srv.apiTokenAuth(next, http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), r)
		if row.OwnerRefused == authenticated {
			t.Errorf("token of %s made %v: owner_refused = %v and authentication accepted = %v, want one of them", row.Principal, row.CreatedAt, row.OwnerRefused, authenticated)
		}
	}
}
