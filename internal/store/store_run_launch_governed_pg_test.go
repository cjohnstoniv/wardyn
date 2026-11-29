// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_CreateRun_KeepsLaunchGoverned: a run created governed, ungoverned or with nothing recorded reads back true,
// false and NULL.
func TestPG_CreateRun_KeepsLaunchGoverned(t *testing.T) {
	ctx := context.Background()
	pg := store.NewPG(runsPGPoolIsolated(t))
	yes, no := true, false
	for _, c := range []struct {
		name string
		in   *bool
	}{{"governed", &yes}, {"ungoverned", &no}, {"nothing recorded", nil}} {
		t.Run(c.name, func(t *testing.T) {
			run := newRun(types.RunPending)
			run.LaunchGoverned = c.in
			created, err := pg.CreateRun(ctx, run)
			if err != nil {
				t.Fatal(err)
			}
			for where, got := range map[string]*bool{"CreateRun": created.LaunchGoverned, "GetRun": runState(t, pg, run.ID).LaunchGoverned} {
				switch {
				case c.in == nil && got != nil:
					t.Errorf("%s: LaunchGoverned = %v, want nil", where, *got)
				case c.in != nil && got == nil:
					t.Errorf("%s: LaunchGoverned = nil, want %v", where, *c.in)
				case c.in != nil && *got != *c.in:
					t.Errorf("%s: LaunchGoverned = %v, want %v", where, *got, *c.in)
				}
			}
		})
	}
}
