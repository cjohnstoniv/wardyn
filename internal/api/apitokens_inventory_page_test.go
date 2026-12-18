// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// pagedInventoryStore serves the deployment-wide token inventory through the store's own window and
// refuses the unpaged reads, so a handler that reads every token fails here. fetched records the size of
// each window the route asked for.
type pagedInventoryStore struct {
	*tokenMemStore
	rows    []types.APIToken
	fetched []int
}

func (s *pagedInventoryStore) ListAPITokens(context.Context) ([]types.APIToken, error) {
	return nil, errors.New("every token in the deployment was read")
}

func (s *pagedInventoryStore) ListAPITokensMintedForOthers(context.Context, bool, time.Time) ([]types.APIToken, error) {
	return nil, errors.New("every minted-for-others token was read")
}

func (s *pagedInventoryStore) window(p store.Page) []types.APIToken {
	end := min(p.Offset+p.Limit, len(s.rows))
	got := s.rows[min(p.Offset, end):end]
	s.fetched = append(s.fetched, len(got))
	return got
}

func (s *pagedInventoryStore) ListAPITokensPage(_ context.Context, p store.Page) ([]types.APIToken, error) {
	return s.window(p), nil
}

func (s *pagedInventoryStore) ListAPITokensMintedForOthersPage(_ context.Context, _ bool, _ time.Time, p store.Page) ([]types.APIToken, error) {
	return s.window(p), nil
}

// The deployment-wide inventory is read one bounded window at a time, and walking the windows lists every
// token whose owner authentication accepts once, however many rows of a window are refused.
func TestListAllAPITokens_PagesTheInventory(t *testing.T) {
	h := newHarness(t)
	now := time.Now().UTC()
	st := &pagedInventoryStore{tokenMemStore: newTokenMemStore()}
	var want []uuid.UUID
	for i := range 7 {
		principal := "pat"
		if i == 1 || i == 2 || i == 5 { // refused owners, two of them side by side
			principal = "gone"
		}
		row := types.APIToken{ID: uuid.New(), Principal: principal, Role: oidc.RoleUser, Name: "n", MintedBy: "admin-1", CreatedAt: now.Add(-time.Duration(i) * time.Minute), IdentityStampedAt: &now}
		st.rows = append(st.rows, row)
		if principal == "pat" {
			want = append(want, row.ID)
		}
	}
	cfg := baseTestConfig(h, st)
	cfg.OIDC = newAccessAuth(t, map[string]string{"sec@corp.example": oidc.RoleSecurityAdmin}, oidc.RoleUser, nil, nil)
	cfg.SessionRevocations = ownerStatus{status: map[string]oidc.SessionStatus{"gone": oidc.SessionDeactivated}}
	srv := New(cfg)
	sec := accessSession(t, "sec", "sec@corp.example", oidc.RoleSecurityAdmin, []string{})

	var got []uuid.UUID
	for offset := 0; ; offset += 2 {
		w := doSSO(t, srv, http.MethodGet, fmt.Sprintf("/api/v1/tokens?minted_for_others=true&limit=2&offset=%d", offset), sec, "")
		var rows []types.APIToken
		if err := json.Unmarshal(w.Body.Bytes(), &rows); w.Code != http.StatusOK || err != nil {
			t.Fatalf("offset %d: %d %s (%v)", offset, w.Code, w.Body.String(), err)
		}
		if len(rows) > 2 {
			t.Fatalf("offset %d: %d rows, want at most the limit of 2", offset, len(rows))
		}
		for _, row := range rows {
			got = append(got, row.ID)
		}
		if w.Header().Get("X-Wardyn-Truncated") != "true" {
			break
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("walking the pages listed %v, want each accepted token once: %v", got, want)
	}
	for _, n := range st.fetched {
		if n > 3 {
			t.Errorf("a request read %d rows from the store, want at most limit+1 = 3 (%v)", n, st.fetched)
		}
	}
}
