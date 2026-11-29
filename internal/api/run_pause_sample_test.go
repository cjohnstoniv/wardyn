// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPauseRun_ACommandAdmittedAfterTheSampleIsNotFrozen: the idle pause reads the run again under its lock, so a
// command admitted between the sample and the lock (its thaw stamps the presence clock) is never frozen, instead
// of frozen and thawed again by the compensation.
func TestPauseRun_ACommandAdmittedAfterTheSampleIsNotFrozen(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stamp       bool
		wantFreezes int
		wantThaws   int
		wantPaused  bool
	}{
		{"a command admitted after the sample", true, 0, 0, false},
		{"nothing since the sample", false, 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPauseFixture(t, time.Hour)
			f.st.waiting = true
			ctx := context.Background()
			sample := f.run
			if tc.stamp {
				if _, err := f.st.StampRunActive(ctx, f.run.ID); err != nil {
					t.Fatal(err)
				}
			}
			f.srv.pauseRun(ctx, f.st, sample, types.PauseWaiting, time.Hour)
			freezes, thaws := f.rn.counts()
			if freezes != tc.wantFreezes || thaws != tc.wantThaws {
				t.Errorf("freezes, thaws = %d, %d; want %d, %d", freezes, thaws, tc.wantFreezes, tc.wantThaws)
			}
			if at, _ := f.st.paused(); (at != nil) != tc.wantPaused {
				t.Errorf("paused at %v, want paused=%v", at, tc.wantPaused)
			}
		})
	}
}
