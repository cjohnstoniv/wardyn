// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// revivedFactsStore is reviveStore plus the revive's write of the run's secret facts, whose claim can be refused.
type revivedFactsStore struct {
	*reviveStore
	store.RunSecretFacts // only RecordRevivedSecretFacts is called
	refuse               bool
	moved                int
}

func (s *revivedFactsStore) MarkRunRevived(ctx context.Context, id uuid.UUID, from types.LostReason, ended *store.EndedKept, limit int, startsAgent bool) (bool, error) {
	if s.refuse {
		return false, nil
	}
	return s.reviveStore.MarkRunRevived(ctx, id, from, ended, limit, startsAgent)
}

func (s *revivedFactsStore) RecordRevivedSecretFacts(context.Context, uuid.UUID, bool, string) error {
	s.moved++
	return nil
}

// TestReviveRun_OnlyAnAdmittedReviveMovesTheSecretFacts: a revive whose claim is refused leaves the run's secret facts
// at the token its last dispatch or revive used; the one that is admitted moves them.
func TestReviveRun_OnlyAnAdmittedReviveMovesTheSecretFacts(t *testing.T) {
	f := newReviveFixture(t)
	st := &revivedFactsStore{reviveStore: f.rs, refuse: true}
	f.srv.cfg.Store = st
	revive := func() int {
		return do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "").Code
	}
	if code := revive(); code != http.StatusConflict || st.moved != 0 {
		t.Fatalf("a revive refused at its claim = %d with %d facts writes, want 409 and none", code, st.moved)
	}
	st.refuse = false
	if code := revive(); code != http.StatusOK || st.moved != 1 {
		t.Fatalf("an admitted revive = %d with %d facts writes, want 200 and one", code, st.moved)
	}
}
