// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestSupportMayEnter_FormerHelperOfAStoppedRunIsToldTheHelpEnded: on a run that has stopped, a person once
// accepted as helper is told the help ended, and anyone never accepted keeps the owner-only refusal. A named
// grant answers ended, as before.
func TestSupportMayEnter_FormerHelperOfAStoppedRunIsToldTheHelpEnded(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		doors        []string
		unnamed, set supportVerdict
	}{
		{"accepted then ended", []string{"terminal"}, supportEndedUnnamed, supportEnded},
		{"never accepted", nil, supportNone, supportEnded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newSupportTermRig(t, tc.doors...)
			if tc.doors != nil {
				rig.endGrant("revoked")
			}
			run := rig.run
			run.State = types.RunStopped
			if rig.srv.supportRunIneligible(run) == "" {
				t.Fatal("a stopped run is eligible; the fixture stopped exercising the refusal")
			}
			if _, v := rig.srv.supportMayEnter(ctx, run, supportHelperSub, uuid.Nil, supportDoorFiles); v != tc.unnamed {
				t.Errorf("no grant named: verdict %d, want %d", v, tc.unnamed)
			}
			if tc.doors != nil {
				if _, v := rig.srv.supportMayEnter(ctx, run, supportHelperSub, rig.grant.ID, supportDoorFiles); v != tc.set {
					t.Errorf("grant named: verdict %d, want %d", v, tc.set)
				}
			}
		})
	}
}
