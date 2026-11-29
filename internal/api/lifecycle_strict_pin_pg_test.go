// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_OwnerChecksRefuseGoneResourcesAndParentOnlyStrict: an extension, a resume and a revive hold a run with a
// strict workspace or a unit-pinned organisation component to a membership at or below the resource's unit, as its
// launch did: one kept in the unit above does not hold it. A recorded workspace or organisation component that has
// been deleted refuses the run (its snapshot row stays), whatever unit it is in, none included.
func TestPG_OwnerChecksRefuseGoneResourcesAndParentOnlyStrict(t *testing.T) {
	e := newAuthorityEnv(t)
	ctx := context.Background()
	f := e.strictFixture(t)
	team := e.personRow(t, f.principal, e.team)
	e.personRow(t, f.principal, e.plat)
	launch := func(body string) types.AgentRun {
		t.Helper()
		return createdRunOf(t, e.st, e.post(t, "/api/v1/runs", f.tok, body))
	}
	ws, comp, ordinary := launch(f.wsBody()), launch(f.compBody()), launch(pinRun(e.team.Name))

	// 1. The owner holds the run's unit and the one above it.
	for name, run := range map[string]types.AgentRun{"workspace": ws, "component": comp, "ordinary": ordinary} {
		wantOwnerChecks(t, name+" run with both memberships", e.ownerChecks(run), "")
	}
	// 2. Only the parent's membership is kept: the resource's unit is the team.
	e.dropRow(t, team)
	for name, run := range map[string]types.AgentRun{"workspace": ws, "component": comp} {
		wantOwnerChecks(t, name+" run with the parent's membership only", e.ownerChecks(run), reasonUnitMembershipGone)
	}
	// 5. The positive control: an ordinary run keeps the parent's reach.
	wantOwnerChecks(t, "ordinary run with the parent's membership only", e.ownerChecks(ordinary), "")
	// 3. The component is deleted; the run's snapshot row stays.
	if _, err := e.st.Pool.Exec(ctx, `DELETE FROM components WHERE id = $1`, f.comp); err != nil {
		t.Fatalf("delete the component: %v", err)
	}
	wantOwnerChecks(t, "component run after the component was deleted", e.ownerChecks(comp), reasonOwnerComponentGone)
	// 4. The workspace is deleted.
	if _, err := e.st.Pool.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, f.ws); err != nil {
		t.Fatalf("delete the workspace: %v", err)
	}
	wantOwnerChecks(t, "workspace run after the workspace was deleted", e.ownerChecks(ws), reasonUnitMembershipGone)
	wantOwnerChecks(t, "ordinary run after the resources were deleted", e.ownerChecks(ordinary), "")

	// 6. A run stored with no unit that records a workspace: it passes while the workspace exists, and is refused
	// once it is deleted.
	plain, err := e.st.CreateWorkspace(ctx, types.Workspace{ID: uuid.New(), Name: "plain-" + uuid.NewString()[:8], Status: types.WorkspaceScanned,
		Sources:   []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeEphemeral, Target: "/home/agent/work"}},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatalf("seed the workspace: %v", err)
	}
	id, now := uuid.New(), time.Now().UTC()
	none, err := e.st.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: "sub-no-unit", Agent: "claude-code", Task: "t",
		ConfinementClass: types.CC2, State: types.RunRunning, WorkspaceIDs: []uuid.UUID{plain.ID},
		SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker"})
	if err != nil {
		t.Fatalf("seed a run with no unit: %v", err)
	}
	wantOwnerChecks(t, "no-unit run with its workspace", e.ownerChecks(none), "")
	if _, err := e.st.Pool.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, plain.ID); err != nil {
		t.Fatalf("delete the workspace: %v", err)
	}
	wantOwnerChecks(t, "no-unit run after its workspace was deleted", e.ownerChecks(none), reasonUnitMembershipGone)
}
