// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-gated coverage for ListApprovalsPage's Since bound. Guarded by WARDYN_TEST_PG.
package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil/approvaltest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_ListApprovalsPageSince: with Since the page holds only the rows requested at or after it, newest first,
// with or without a state filter; the zero time reads every row.
func TestPG_ListApprovalsPageSince(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	run := persistRun(t, ctx, pool, newRun(types.RunRunning))
	now := time.Now().UTC().Truncate(time.Microsecond)
	raise := approvaltest.RaiseCtx(ctx, t, pool, run.ID)

	ids := map[string]uuid.UUID{}
	for i, age := range []struct {
		name string
		by   time.Duration
	}{{"ten days", 10 * 24 * time.Hour}, {"three days", 3 * 24 * time.Hour}, {"an hour", time.Hour}} {
		ap, err := pg.CreateApproval(raise, types.ApprovalRequest{
			ID: uuid.New(), RunID: run.ID, Kind: types.ApprovalToolCall, RequestedScope: []byte(fmt.Sprintf(`{"n":%d}`, i)),
			State: types.ApprovalPending, RequestedAt: now.Add(-age.by),
		})
		if err != nil {
			t.Fatalf("create approval %s: %v", age.name, err)
		}
		ids[age.name] = ap.ID
	}
	since := now.Add(-7 * 24 * time.Hour)
	for _, state := range []types.ApprovalState{"", types.ApprovalPending} {
		got, err := pg.ListApprovalsPage(ctx, state, store.Page{Limit: 10, Since: since})
		if err != nil {
			t.Fatalf("state %q: %v", state, err)
		}
		if len(got) != 2 || got[0].ID != ids["an hour"] || got[1].ID != ids["three days"] {
			t.Errorf("state %q with Since: got %d row(s) %v, want an hour then three days", state, len(got), got)
		}
	}
	all, err := pg.ListApprovalsPage(ctx, "", store.Page{Limit: 10})
	if err != nil || len(all) != 3 {
		t.Errorf("zero Since: %d rows, err %v, want all three", len(all), err)
	}
}
