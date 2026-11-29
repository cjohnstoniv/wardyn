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
	ws := uuid.New()
	rig := newRouteRig(t, map[string]func(http.ResponseWriter, []byte){
		"PUT /api/v1/workspaces/" + ws.String() + "/owning-unit": replyJSON(http.StatusAccepted, map[string]any{
			"pending_change": map[string]any{
				"id": uuid.New(), "target_kind": "workspace_owning_unit", "op": "update", "target_key": ws.String(),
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
	if strings.Contains(out, "is not pinned") {
		t.Errorf("stdout = %q claims the workspace is unpinned", out)
	}
}
