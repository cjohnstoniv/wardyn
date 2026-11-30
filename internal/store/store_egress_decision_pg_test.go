// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-gated coverage for the two paths the decision-scope work added that
// no other suite reaches: AddWorkspaceEgressDecision's single atomic UPDATE, and
// the agent_runs.workspace_ids round trip. Guarded by WARDYN_TEST_PG.
//
// Both are invisible to `go build` and to `make ci` — a wrong jsonb operator or
// a mis-ordered column list compiles perfectly and fails only against a real
// server, which is exactly why they are here rather than in a fake.
package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil/approvaltest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// newEgressWorkspace creates a minimal onboarded workspace to decide against.
func newEgressWorkspace(t *testing.T, pg store.PG, ctx context.Context) types.Workspace {
	t.Helper()
	now := time.Now().UTC()
	ws, err := pg.CreateWorkspace(ctx, types.Workspace{
		ID:        uuid.New(),
		Name:      "ws-egress-" + uuid.NewString(),
		Sources:   []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeEphemeral, Target: "/home/agent/work"}},
		Status:    types.WorkspaceScanned,
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	return ws
}

func has(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// TestPG_AddWorkspaceEgressDecision covers every branch of the one statement an
// `always` decision runs. The cross-list move is the load-bearing one: deny beats
// allow everywhere the proxy evaluates policy, so a host left on BOTH lists makes
// one direction a silent no-op — the UI says approved and the next run still
// blocks.
func TestPG_AddWorkspaceEgressDecision(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	t.Run("approve on a NULL column starts the list", func(t *testing.T) {
		ws := newEgressWorkspace(t, pg, ctx)
		// Both columns are nullable with no DEFAULT, so this is the state every
		// brand-new workspace is in. Without COALESCE the cap guard evaluates
		// NULL < 64 => NULL, zero rows update, and the caller reports "cap
		// reached" on the very first use.
		got, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "registry.npmjs.org", true, 64)
		if err != nil {
			t.Fatalf("approve on NULL column: %v", err)
		}
		if !has(got.ApprovedEgress, "registry.npmjs.org") {
			t.Fatalf("approved_egress = %v, want it to contain the host", got.ApprovedEgress)
		}
	})

	t.Run("deny moves the host across lists atomically", func(t *testing.T) {
		ws := newEgressWorkspace(t, pg, ctx)
		if _, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "evil.example.com", true, 64); err != nil {
			t.Fatalf("seed approve: %v", err)
		}
		got, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "evil.example.com", false, 64)
		if err != nil {
			t.Fatalf("deny: %v", err)
		}
		if !has(got.DeniedEgress, "evil.example.com") {
			t.Fatalf("denied_egress = %v, want the host", got.DeniedEgress)
		}
		if has(got.ApprovedEgress, "evil.example.com") {
			t.Fatal("host stayed on approved_egress after a deny — deny beats allow, so the approve would be a silent no-op")
		}
	})

	t.Run("re-deciding the same host is idempotent, not a duplicate", func(t *testing.T) {
		ws := newEgressWorkspace(t, pg, ctx)
		for i := 0; i < 3; i++ {
			if _, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "pypi.org", true, 64); err != nil {
				t.Fatalf("approve #%d: %v", i+1, err)
			}
		}
		got, err := pg.GetWorkspace(ctx, ws.ID)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		n := 0
		for _, h := range got.ApprovedEgress {
			if h == "pypi.org" {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("host appears %d times after 3 approves, want 1 (dedupe must not grow the array or burn cap)", n)
		}
	})

	t.Run("cap refuses a NEW host but allows an idempotent re-decide", func(t *testing.T) {
		ws := newEgressWorkspace(t, pg, ctx)
		const cap = 3
		for i, h := range []string{"a.example.com", "b.example.com", "c.example.com"} {
			if _, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, h, true, cap); err != nil {
				t.Fatalf("fill #%d: %v", i+1, err)
			}
		}
		if _, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "d.example.com", true, cap); err == nil {
			t.Fatal("a NEW host at cap was accepted, want a cap error")
		}
		// The already-listed host must still succeed: with dedupe the write is a
		// no-op, so reporting "cap reached" for something that changed nothing
		// would be a lie.
		if _, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "a.example.com", true, cap); err != nil {
			t.Fatalf("idempotent re-decide at cap: %v, want success", err)
		}
	})

	t.Run("the cap follows the direction being written", func(t *testing.T) {
		ws := newEgressWorkspace(t, pg, ctx)
		const cap = 2
		for _, h := range []string{"x.example.com", "y.example.com"} {
			if _, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, h, true, cap); err != nil {
				t.Fatalf("fill approved: %v", err)
			}
		}
		// approved_egress is now full, but denied_egress is empty — guarding the
		// wrong column would refuse this.
		if _, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "z.example.com", false, cap); err != nil {
			t.Fatalf("deny with a FULL approved list: %v, want success (the cap must guard the target list only)", err)
		}
	})
}

// TestPG_AddWorkspaceEgressDecisionFreshness pins WithEgressDecidedAt against the
// real statements: a decision stamped BEFORE the operator's list edit writes
// nothing (and says so), one at or after it writes, and a call with no option
// behaves exactly as the live write-back always has.
func TestPG_AddWorkspaceEgressDecisionFreshness(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	for _, allow := range []bool{true, false} {
		name := map[bool]string{true: "approve", false: "deny"}[allow]
		listOf := func(w types.Workspace) []string {
			if allow {
				return w.ApprovedEgress
			}
			return w.DeniedEgress
		}
		ws := newEgressWorkspace(t, pg, ctx)
		edited, err := pg.SetWorkspaceApprovedEgress(ctx, ws.ID, nil)
		if err != nil || edited.EgressEditedAt == nil {
			t.Fatalf("%s: list edit: %v (stamp %v)", name, err, edited.EgressEditedAt)
		}
		stamp := *edited.EgressEditedAt

		stale := store.WithEgressDecidedAt(ctx, stamp.Add(-time.Minute))
		if _, err := pg.AddWorkspaceEgressDecision(stale, ws.ID, "old.example.com", allow, 64); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("%s: a decision older than the list edit: err = %v, want ErrConflict", name, err)
		}
		if got, _ := pg.GetWorkspace(ctx, ws.ID); has(listOf(got), "old.example.com") {
			t.Fatalf("%s: the stale decision wrote the host: %v", name, listOf(got))
		}

		fresh := store.WithEgressDecidedAt(ctx, stamp)
		got, err := pg.AddWorkspaceEgressDecision(fresh, ws.ID, "same-moment.example.com", allow, 64)
		if err != nil || !has(listOf(got), "same-moment.example.com") {
			t.Fatalf("%s: a decision at the edit's own moment: %v / %v, want it written", name, err, listOf(got))
		}

		got, err = pg.AddWorkspaceEgressDecision(ctx, ws.ID, "no-option.example.com", allow, 64)
		if err != nil || !has(listOf(got), "no-option.example.com") {
			t.Fatalf("%s: no option: %v / %v, want the unconditional write", name, err, listOf(got))
		}
	}
}

// TestPG_SetWorkspaceDeniedEgress covers the revocation route's store call — the
// only cure for a workspace whose permanent deny broke its own credential
// injection, so it has to actually clear.
func TestPG_SetWorkspaceDeniedEgress(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	ws := newEgressWorkspace(t, pg, ctx)

	if _, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "blocked.example.com", false, 64); err != nil {
		t.Fatalf("seed deny: %v", err)
	}
	got, err := pg.SetWorkspaceDeniedEgress(ctx, ws.ID, nil)
	if err != nil {
		t.Fatalf("clear denied egress: %v", err)
	}
	if len(got.DeniedEgress) != 0 {
		t.Fatalf("denied_egress = %v after a full-replace with nil, want empty", got.DeniedEgress)
	}
}

// TestPG_RunWorkspaceIDsRoundTrip pins the agent_runs.workspace_ids column
// through EVERY reader that shares scanRun's positional column list. A missed
// list compiles fine and fails only on the path that uses it — and one of those
// paths (ClaimStaleRunWatchers) only runs on a control-plane restart with a live
// sandbox, which is the least-exercised code path in the product.
func TestPG_RunWorkspaceIDsRoundTrip(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	want := []uuid.UUID{uuid.New(), uuid.New()}
	now := time.Now().UTC()
	created, err := pg.CreateRun(ctx, types.AgentRun{
		ID: uuid.New(), CreatedAt: now, UpdatedAt: now,
		CreatedBy: "op@example.com", Agent: "claude-code", Task: "scope round trip",
		ConfinementClass: types.CC1, State: types.RunPending,
		SPIFFEID:     "spiffe://test/agent-run/" + uuid.NewString(),
		RunnerTarget: "docker",
		WorkspaceIDs: want,
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if len(created.WorkspaceIDs) != len(want) || created.WorkspaceIDs[0] != want[0] || created.WorkspaceIDs[1] != want[1] {
		t.Fatalf("CreateRun RETURNING workspace_ids = %v, want %v", created.WorkspaceIDs, want)
	}

	got, err := pg.GetRun(ctx, created.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if len(got.WorkspaceIDs) != len(want) {
		t.Fatalf("GetRun workspace_ids = %v, want %v", got.WorkspaceIDs, want)
	}

	// The list readers share the same column list; a missed one surfaces here as
	// a scan error rather than as wrong data.
	if _, err := pg.ListRunsPage(ctx, store.Page{Limit: 50}); err != nil {
		t.Fatalf("ListRunsPage: %v", err)
	}
	if _, err := pg.ListRunsPageByCreator(ctx, "op@example.com", store.Page{Limit: 50}, nil); err != nil {
		t.Fatalf("ListRunsPageByCreator: %v", err)
	}
}

// TestPG_RunWorkspaceIDsNilRoundTrip: a run that references no onboarded
// workspace must store NULL and read back as an empty slice, because that is the
// value rule 5 keys on to refuse an `always` decision. A non-nil empty slice
// would write '{}' instead, which is a different value on the wire.
func TestPG_RunWorkspaceIDsNilRoundTrip(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	now := time.Now().UTC()
	created, err := pg.CreateRun(ctx, types.AgentRun{
		ID: uuid.New(), CreatedAt: now, UpdatedAt: now,
		CreatedBy: "op@example.com", Agent: "claude-code", Task: "no workspace",
		ConfinementClass: types.CC1, State: types.RunPending,
		SPIFFEID:     "spiffe://test/agent-run/" + uuid.NewString(),
		RunnerTarget: "docker",
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if len(created.WorkspaceIDs) != 0 {
		t.Fatalf("workspace_ids = %v for a workspace-free run, want empty", created.WorkspaceIDs)
	}
}

// TestPG_DecideApprovalPersistsScope is the guard for the sweep item that "reads
// as done while doing nothing": DecideApproval's SET clause is a SEPARATE list
// from its RETURNING, so updating only the RETURNING echoes the un-updated row
// back and the scope silently never persists — taking the `always` write-back
// with it, since that is gated on the round-tripped value.
func TestPG_DecideApprovalPersistsScope(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)

	now := time.Now().UTC()
	run, err := pg.CreateRun(ctx, types.AgentRun{
		ID: uuid.New(), CreatedAt: now, UpdatedAt: now,
		CreatedBy: "op@example.com", Agent: "claude-code", Task: "scope persist",
		ConfinementClass: types.CC1, State: types.RunPending,
		SPIFFEID:     "spiffe://test/agent-run/" + uuid.NewString(),
		RunnerTarget: "docker",
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	ap, err := pg.CreateApproval(approvaltest.RaiseCtx(ctx, t, pool, run.ID), types.ApprovalRequest{
		ID: uuid.New(), RunID: run.ID, Kind: types.ApprovalEgressDomain,
		RequestedScope: []byte(`{"host":"registry.npmjs.org"}`),
		State:          types.ApprovalPending, RequestedAt: now,
	})
	if err != nil {
		t.Fatalf("create approval: %v", err)
	}
	// A PENDING row carries no decision, so its scope must be empty — DEFAULT
	// 'run' here would assert a decision nobody made.
	if ap.DecisionScope != "" {
		t.Fatalf("PENDING decision_scope = %q, want empty", ap.DecisionScope)
	}

	until := now.Add(2 * time.Hour)
	decided, err := pg.DecideApproval(ctx, ap.ID, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "op@example.com", Reason: "ok",
		Scope: types.ScopeUntil, ExpiresAt: &until,
	})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if decided.DecisionScope != types.ScopeUntil {
		t.Fatalf("returned decision_scope = %q, want %q", decided.DecisionScope, types.ScopeUntil)
	}
	// Re-read from the DB: the RETURNING can echo a value the SET never wrote.
	reread, err := pg.GetApproval(ctx, ap.ID)
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if reread.DecisionScope != types.ScopeUntil {
		t.Fatalf("PERSISTED decision_scope = %q, want %q — the SET clause did not carry the scope", reread.DecisionScope, types.ScopeUntil)
	}
	// Compare at MICROSECOND precision: TIMESTAMPTZ stores microseconds, so a
	// Go time.Time carrying nanoseconds never round-trips Equal. Truncating is
	// the honest assertion — and it is worth pinning, because an `until` deadline
	// silently losing its sub-microsecond tail is fine while a test that demands
	// exact equality is a permanent flake.
	if reread.DecisionExpiresAt == nil ||
		!reread.DecisionExpiresAt.Truncate(time.Microsecond).Equal(until.UTC().Truncate(time.Microsecond)) {
		t.Fatalf("persisted decision_expires_at = %v, want %v", reread.DecisionExpiresAt, until.UTC())
	}
}

// TestPG_EgressEditedAtMarksOnlyTheOperatorsListEdits pins the column the boot
// heal reads, against the real statements. The Go-side fakes stamp it too, so
// only a live server can prove the two agree — and getting it backwards is
// silent both ways: stamping in AddWorkspaceEgressDecision makes the heal
// suppress its own future re-applies, and NOT stamping in the PUTs re-opens the
// resurrection of a host the operator removed (ReconcileWorkspaceEgressDecisions).
func TestPG_EgressEditedAtMarksOnlyTheOperatorsListEdits(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	ws := newEgressWorkspace(t, pg, ctx)

	if ws.EgressEditedAt != nil {
		t.Fatalf("a fresh workspace claims an egress-list edit (%v) — NULL must mean 'never edited', or every pre-upgrade decision stops healing", ws.EgressEditedAt)
	}

	decided, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "registry.npmjs.org", true, 64)
	if err != nil {
		t.Fatalf("approve always: %v", err)
	}
	if decided.EgressEditedAt != nil {
		t.Errorf("a decision stamped egress_edited_at (%v) — a decision is not an operator override of itself", decided.EgressEditedAt)
	}

	edited, err := pg.SetWorkspaceApprovedEgress(ctx, ws.ID, nil)
	if err != nil {
		t.Fatalf("approved-egress PUT: %v", err)
	}
	if edited.EgressEditedAt == nil {
		t.Fatal("the approved-egress PUT did not stamp egress_edited_at — the documented undo would be re-widened at the next boot")
	}
	first := *edited.EgressEditedAt

	denied, err := pg.SetWorkspaceDeniedEgress(ctx, ws.ID, []string{"evil.example.com"})
	if err != nil {
		t.Fatalf("denied-egress PUT: %v", err)
	}
	if denied.EgressEditedAt == nil || denied.EgressEditedAt.Before(first) {
		t.Errorf("the denied-egress PUT left the stamp at %v (was %v) — both operator PUTs move it forward", denied.EgressEditedAt, first)
	}

	// And a plain re-read carries it: this is the value the heal compares against.
	got, err := pg.GetWorkspace(ctx, ws.ID)
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if got.EgressEditedAt == nil || !got.EgressEditedAt.Equal(*denied.EgressEditedAt) {
		t.Errorf("GetWorkspace returned egress_edited_at %v, want the written %v", got.EgressEditedAt, denied.EgressEditedAt)
	}

	// UpdateWorkspace is the THIRD durable writer of approved_egress
	// (handleUpdateWorkspace clears the list on a composition change). It must
	// CARRY the field: omitting the column from its SET clause meant that clear
	// left the stamp wherever the last scoped setter put it, and the boot heal
	// re-applied every `always` approval onto the emptied list. It must not
	// STAMP it either (0055) — an unrelated edit restates what it read.
	got.EgressEditedAt = nil
	cleared, err := pg.UpdateWorkspace(ctx, ws.ID, got, false)
	if err != nil {
		t.Fatalf("UpdateWorkspace (clearing the stamp): %v", err)
	}
	if cleared.EgressEditedAt != nil {
		t.Errorf("UpdateWorkspace ignored the caller's nil egress_edited_at (%v) — it must persist what the handler decided, not what the row already held", cleared.EgressEditedAt)
	}
	stamp := time.Now().UTC().Truncate(time.Microsecond)
	cleared.EgressEditedAt = &stamp
	stamped, err := pg.UpdateWorkspace(ctx, ws.ID, cleared, false)
	if err != nil {
		t.Fatalf("UpdateWorkspace (stamping the composition edit): %v", err)
	}
	if stamped.EgressEditedAt == nil || !stamped.EgressEditedAt.Truncate(time.Microsecond).Equal(stamp) {
		t.Errorf("UpdateWorkspace persisted egress_edited_at %v, want %v — without this column in its SET clause a composition edit clears approved_egress and the next boot re-widens it", stamped.EgressEditedAt, stamp)
	}

	// And the stamping arm, which is the other half and the one the
	// handler now uses: handleUpdateWorkspace no longer stamps in Go, it asks —
	// and the value must come from the DATABASE. The Go-side fake models this,
	// so an api-level test cannot tell the CASE expression from the fake's own
	// stamping; only a live server can. The carried value handed in here is a
	// recognisable app-clock instant well in the past: if it comes back, the
	// stamp is the caller's and the skew is back inside the boot heal's only
	// newer-action guard.
	carried := time.Now().UTC().Add(-90 * time.Minute).Truncate(time.Microsecond)
	stamped.EgressEditedAt = &carried
	restamped, err := pg.UpdateWorkspace(ctx, ws.ID, stamped, true)
	if err != nil {
		t.Fatalf("UpdateWorkspace (asking for the stamp): %v", err)
	}
	if restamped.EgressEditedAt == nil {
		t.Fatal("UpdateWorkspace was asked to stamp egress_edited_at and wrote NULL — the composition edit that clears approved_egress would be re-widened at the next boot")
	}
	if restamped.EgressEditedAt.Equal(carried) {
		t.Errorf("UpdateWorkspace echoed the caller's %v instead of stamping now(). The value is compared against "+
			"approvals.decided_at, which Postgres stamps, so a stamp from wardynd's clock puts the daemon/DB skew "+
			"straight back into the heal's only newer-action guard — fail-OPEN when the daemon runs behind", carried)
	}
	var dbNow time.Time
	if err := pool.QueryRow(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		t.Fatalf("read the database clock: %v", err)
	}
	if restamped.EgressEditedAt.After(dbNow) {
		t.Errorf("egress_edited_at = %v, which is AFTER the database's own clock (%v) — the stamp did not come "+
			"from now()", restamped.EgressEditedAt, dbNow)
	}
	if restamped.EgressEditedAt.Before(carried) {
		t.Errorf("egress_edited_at = %v, older than the value it replaced (%v) — a stamp must move the column forward", restamped.EgressEditedAt, carried)
	}
}

// TestPG_EgressListSaveRefusesAStaleVersion: a full-list save made under a version read before an
// "always" decision is refused, and the decided host is still on its list. Without the version
// condition the save wrote unconditionally and stamped the edit, so the boot heal left it dropped.
func TestPG_EgressListSaveRefusesAStaleVersion(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	for _, allow := range []bool{true, false} {
		ws := newEgressWorkspace(t, pg, ctx)
		read, err := pg.GetWorkspace(ctx, ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pg.AddWorkspaceEgressDecision(ctx, ws.ID, "decided.example.com", allow, 64); err != nil {
			t.Fatalf("allow=%v decision: %v", allow, err)
		}
		set, list := pg.SetWorkspaceApprovedEgress, func(w types.Workspace) []string { return w.ApprovedEgress }
		if !allow {
			set, list = pg.SetWorkspaceDeniedEgress, func(w types.Workspace) []string { return w.DeniedEgress }
		}
		if _, err := set(store.WithWorkspaceSeenAt(ctx, read.UpdatedAt), ws.ID, nil); !errors.Is(err, store.ErrWorkspaceStale) {
			t.Fatalf("allow=%v stale save: err = %v, want ErrWorkspaceStale", allow, err)
		}
		got, _ := pg.GetWorkspace(ctx, ws.ID)
		if !has(list(got), "decided.example.com") {
			t.Fatalf("allow=%v: the stale save dropped the decided host: %v", allow, list(got))
		}
		if _, err := set(store.WithWorkspaceSeenAt(ctx, got.UpdatedAt), ws.ID, nil); err != nil {
			t.Fatalf("allow=%v save at the current version: %v", allow, err)
		}
		if _, err := set(ctx, ws.ID, []string{"free.example.com"}); err != nil {
			t.Fatalf("allow=%v unconditional save: %v", allow, err)
		}
	}
}
