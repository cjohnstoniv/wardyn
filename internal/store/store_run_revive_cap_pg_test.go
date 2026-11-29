// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_ReviveClaimRefusedPastLifetimeCap: the claim itself refuses a run whose lifetime cap or end has
// passed, on the database's clock, so a revive whose cap passed after it read the run restarts nothing. A run
// whose cap or end is still ahead is claimed.
func TestPG_ReviveClaimRefusedPastLifetimeCap(t *testing.T) {
	for _, c := range []struct {
		name string
		from types.LostReason // "" is a live run, which the claim reads without a lost mark
		set  string
	}{
		{"a lost run's cap", types.LostOutage, "lifetime_cap_at"},
		{"a live run's end", "", "ends_at"},
		{"a lost run's end", types.LostReboot, "ends_at"},
	} {
		for _, past := range []bool{true, false} {
			name := c.name + " ahead"
			offset := "now() + interval '1 hour'"
			if past {
				name, offset = c.name+" passed", "now() - interval '1 second'"
			}
			t.Run(name, func(t *testing.T) {
				pool := runsPGPool(t)
				ctx := context.Background()
				pg := store.NewPG(pool)
				r := newRun(types.RunRunning)
				persistRun(t, ctx, pool, r)
				if c.from != "" {
					loseRunPG(t, ctx, pool, r.ID, c.from)
				}
				if _, err := pool.Exec(ctx, `UPDATE agent_runs SET `+c.set+` = `+offset+` WHERE id = $1`, r.ID); err != nil {
					t.Fatal(err)
				}
				got, err := pg.MarkRunRevivedAtSlot(ctx, r.ID, c.from, nil, 0, false, store.PolicySlot{})
				if err != nil {
					t.Fatalf("MarkRunRevivedAtSlot: %v", err)
				}
				if want := !past; got != want {
					t.Errorf("claimed = %v, want %v", got, want)
				}
			})
		}
	}
}
