// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The shared single-use record of model-provider endpoint sign-in states (migration 0709). Guarded by
// WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// A state is spent once, however many callbacks race for it, and its record is pruned an hour after the attempt
// that carried it expired.
func TestPG_SpendEndpointOIDCState_IsSingleUse(t *testing.T) {
	st := store.NewPG(runsPGPoolIsolated(t))
	ctx := context.Background()
	digest := func(c string) string { return strings.Repeat(c, 64) }
	until := time.Now().Add(10 * time.Minute)

	var wg sync.WaitGroup
	var won atomic.Int32
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.SpendEndpointOIDCState(ctx, digest("a"), until)
			if err != nil {
				t.Errorf("spend: %v", err)
			}
			if ok {
				won.Add(1)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("%d callbacks spent one state; want exactly 1", won.Load())
	}
	if ok, err := st.SpendEndpointOIDCState(ctx, digest("a"), until); err != nil || ok {
		t.Errorf("second spend = %v, %v; want refused", ok, err)
	}
	if ok, err := st.SpendEndpointOIDCState(ctx, digest("b"), until); err != nil || !ok {
		t.Errorf("another state = %v, %v; want spent", ok, err)
	}

	// A record whose attempt expired two hours ago is pruned by the next spend; one expired a minute ago stays.
	if ok, err := st.SpendEndpointOIDCState(ctx, digest("c"), time.Now().Add(-2*time.Hour)); err != nil || !ok {
		t.Fatalf("old state = %v, %v", ok, err)
	}
	if ok, err := st.SpendEndpointOIDCState(ctx, digest("d"), time.Now().Add(-time.Minute)); err != nil || !ok {
		t.Fatalf("recently expired state = %v, %v", ok, err)
	}
	if _, err := st.SpendEndpointOIDCState(ctx, digest("e"), until); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM endpoint_oidc_spent_states WHERE state_sha256 = ANY($1)`,
		[]string{digest("c"), digest("d")}).Scan(&left); err != nil || left != 1 {
		t.Errorf("after the prune %d of the two expired records remain (%v); want only the recent one", left, err)
	}
}
