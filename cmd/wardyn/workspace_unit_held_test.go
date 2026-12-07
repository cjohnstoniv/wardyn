// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestWorkspaceSetUnitHeldExitsZero: an unpin the server holds for a second approver is stored, not applied,
// so the command exits 0 and says it is pending, as the other held writes do. It does not say "not pinned".
func TestWorkspaceSetUnitHeldExitsZero(t *testing.T) {
	ws, change := uuid.New(), uuid.New()
	rig := newRouteRig(t, map[string]func(http.ResponseWriter, []byte){
		"PUT /api/v1/workspaces/" + ws.String() + "/owning-unit": replyJSON(http.StatusAccepted, map[string]any{
			"pending_change": map[string]any{
				"id": change, "target_kind": "workspace_owning_unit", "op": "update", "target_key": ws.String(),
				"state": "pending", "proposed_by": "alice",
				"proposed_at": time.Now().UTC().Format(time.RFC3339),
				"expires_at":  time.Now().Add(72 * time.Hour).UTC().Format(time.RFC3339),
				"diff":        map[string]any{"changed": []string{"owning_unit_id"}},
			},
		}),
	})
	out, err := rig.run(t, "workspace", "set-unit", ws.String(), "--none")
	if err != nil {
		t.Fatalf("a held unpin returned %v (exit %d), want exit 0", err, exitCodeFor(err))
	}
	if !strings.Contains(out, "pending approval: 1 change(s)") {
		t.Errorf("stdout = %q, want it to say the change is pending approval", out)
	}
	if !strings.Contains(out, "changes approve "+change.String()) {
		t.Errorf("stdout = %q, want it to name the proposal id %s", out, change)
	}
	if strings.Contains(out, "is not pinned") {
		t.Errorf("stdout = %q claims the workspace is unpinned", out)
	}
}

// TestWorkspaceSetUnitAppliedSaysPinnedOrNot: an applied pin and an applied unpin each say what happened, and
// neither says a change is pending.
func TestWorkspaceSetUnitAppliedSaysPinnedOrNot(t *testing.T) {
	ws, unit := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name string
		args []string
		body map[string]any
		want string
	}{
		{"pin", []string{unit.String()}, map[string]any{"id": ws, "owning_unit_id": unit, "owning_unit_name": "Platform"}, "is pinned to unit Platform"},
		{"unpin", []string{"--none"}, map[string]any{"id": ws}, "is not pinned to a unit"},
	} {
		rig := newRouteRig(t, map[string]func(http.ResponseWriter, []byte){
			"PUT /api/v1/workspaces/" + ws.String() + "/owning-unit": replyJSON(http.StatusOK, tc.body),
		})
		out, err := rig.run(t, append([]string{"workspace", "set-unit", ws.String()}, tc.args...)...)
		if err != nil || !strings.Contains(out, tc.want) || strings.Contains(out, "pending") {
			t.Errorf("%s: out = %q, err = %v, want %q and no pending text", tc.name, out, err, tc.want)
		}
	}
}
