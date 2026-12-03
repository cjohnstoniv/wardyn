// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed test for agent_runs.trace_id (migration 0461): a traced run's trace id, written once at create.
// Guarded by WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestCreateRunStoresTraceID: a run created with a trace id reads it back, from the create's own return and from
// a later read, on both insert statements; a run without one reads "".
func TestCreateRunStoresTraceID(t *testing.T) {
	st, _ := isolatedStore(t)
	ctx := context.Background()
	portal := newIssuerPortal(t, st, "").Delegate
	const traceID = "0af7651916cd43dd8448eb211c80319c"
	for name, tc := range map[string]struct {
		portal bool
		trace  string
	}{
		"traced":           {false, traceID},
		"untraced":         {false, ""},
		"portal, traced":   {true, traceID},
		"portal, no trace": {true, ""},
	} {
		r := newRun(types.RunRunning)
		r.TraceID = tc.trace
		if tc.portal {
			r.CreatedVia, r.PortalDrives = &portal.ID, true
		}
		created, err := st.CreateRun(ctx, r)
		if err != nil {
			t.Fatalf("%s: create: %v", name, err)
		}
		got, err := st.GetRun(ctx, r.ID)
		if err != nil {
			t.Fatalf("%s: get: %v", name, err)
		}
		if created.TraceID != tc.trace || got.TraceID != tc.trace {
			t.Errorf("%s: trace id read back as %q (create) and %q (get), want %q", name, created.TraceID, got.TraceID, tc.trace)
		}
	}
}
