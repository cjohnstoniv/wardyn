// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// treeStore serves a tree of runs and, like store.PG, lets a kill move a run and clear its sandbox ref.
type treeStore struct {
	unsupportedRunStore
	mu   sync.Mutex
	runs map[uuid.UUID]*types.AgentRun
}

func (s *treeStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return types.AgentRun{}, store.ErrNotFound
	}
	return *r, nil
}

func (s *treeStore) UpdateRunStateIf(_ context.Context, id uuid.UUID, from, to types.RunState) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok || r.State != from {
		return false, nil
	}
	r.State = to
	return true, nil
}

func (s *treeStore) ClearSandboxRefRetaining(_ context.Context, id uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.runs[id]; ok {
		r.SandboxRef = ""
	}
	return nil
}

func (s *treeStore) RunAncestors(_ context.Context, id uuid.UUID) ([]types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.AgentRun
	for r := s.runs[id]; r != nil && r.ParentRunID != nil; r = s.runs[*r.ParentRunID] {
		out = append(out, *s.runs[*r.ParentRunID])
	}
	return out, nil
}

// RunLiveDescendants is id's descendants that are not ended, or are KILLED with a sandbox still held, deepest first.
func (s *treeStore) RunLiveDescendants(_ context.Context, id uuid.UUID) ([]types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.AgentRun
	var walk func(parent uuid.UUID)
	walk = func(parent uuid.UUID) {
		for _, r := range s.runs {
			if r.ParentRunID == nil || *r.ParentRunID != parent {
				continue
			}
			if !r.State.IsTerminal() || (r.State == types.RunKilled && r.SandboxRef != "") {
				out = append(out, *r)
			}
			walk(r.ID)
		}
	}
	walk(id)
	slices.SortFunc(out, func(a, b types.AgentRun) int { return b.ChildDepth - a.ChildDepth })
	return out, nil
}

func (s *treeStore) OrphanChildRuns(_ context.Context, limit int) ([]types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.AgentRun
	for _, r := range s.runs {
		if r.ParentRunID == nil || r.State.IsTerminal() {
			continue
		}
		if p := s.runs[*r.ParentRunID]; p != nil && runPastItsEnd(*p) && len(out) < limit {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (s *treeStore) RunTreeLedger(context.Context, uuid.UUID) (int64, bool, error) {
	return 0, false, nil
}
func (s *treeStore) SetRunTreeRootMax(context.Context, uuid.UUID, int64) error { return nil }
func (s *treeStore) RunTreeRootMax(context.Context, uuid.UUID) (int64, error)  { return 0, nil }

var _ store.RunTrees = (*treeStore)(nil)

func (s *treeStore) state(id uuid.UUID) types.RunState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[id].State
}

// treeRunner answers each sandbox stop by its ref from a table, and records the order of the stops.
type treeRunner struct {
	*fakeRunner
	mu    sync.Mutex
	errs  map[string]error
	first map[string]error // a ref's first stop answers this once, then errs decides
	order []string
}

func (r *treeRunner) KillSandbox(_ context.Context, ref string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = append(r.order, ref)
	if err, ok := r.first[ref]; ok {
		delete(r.first, ref)
		return err
	}
	return r.errs[ref]
}

func (r *treeRunner) release(ref string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.errs, ref)
}

func (r *treeRunner) stops() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.order)
}

// treeRig is a three-level tree of RUNNING runs, each with a sandbox: root, child and grand (the child's child).
type treeRig struct {
	h                  *harness
	srv                *Server
	st                 *treeStore
	rr                 *treeRunner
	root, child, grand uuid.UUID
}

func newTreeRig(t *testing.T, errs map[string]error) *treeRig {
	t.Helper()
	prevWindow, prevRetry := killConfirmWindow, killConfirmRetry
	killConfirmWindow, killConfirmRetry = 10*time.Second, 5*time.Millisecond
	t.Cleanup(func() { killConfirmWindow, killConfirmRetry = prevWindow, prevRetry })
	h := newHarness(t)
	g := &treeRig{h: h, root: uuid.New(), child: uuid.New(), grand: uuid.New()}
	mk := func(id uuid.UUID, parent *uuid.UUID, depth int) *types.AgentRun {
		return &types.AgentRun{ID: id, State: types.RunRunning, SandboxRef: "sbx-" + id.String(), ParentRunID: parent, ChildDepth: depth}
	}
	g.st = &treeStore{runs: map[uuid.UUID]*types.AgentRun{
		g.root:  mk(g.root, nil, 0),
		g.child: mk(g.child, &g.root, 1),
		g.grand: mk(g.grand, &g.child, 2),
	}}
	if errs == nil {
		errs = map[string]error{}
	}
	g.rr = &treeRunner{fakeRunner: &fakeRunner{}, errs: errs}
	cfg := baseTestConfig(h, g.st)
	cfg.Runner = g.rr
	g.srv = New(cfg)
	return g
}

func (g *treeRig) ref(id uuid.UUID) string { return "sbx-" + id.String() }

func (g *treeRig) killRoot(t *testing.T) (int, map[string]any) {
	t.Helper()
	w := do(t, g.srv, http.MethodPost, "/api/v1/runs/"+g.root.String()+"/kill", adminToken, "")
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("kill body %q: %v", w.Body.String(), err)
	}
	return w.Code, body
}

// rows are the audit rows of one action for one run, in the order they were written.
func (g *treeRig) rows(action string, id uuid.UUID) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range g.h.audit.snapshot() {
		if ev.Action == action && ev.RunID != nil && *ev.RunID == id {
			out = append(out, ev)
		}
	}
	return out
}

// auditIndex is the position of the run's first row of the action in the whole audit log, or -1.
func (g *treeRig) auditIndex(action string, id uuid.UUID, outcome string) int {
	for i, ev := range g.h.audit.snapshot() {
		if ev.Action == action && ev.Outcome == outcome && ev.RunID != nil && *ev.RunID == id {
			return i
		}
	}
	return -1
}

func (g *treeRig) wantCause(t *testing.T, id uuid.UUID, cause string, parent uuid.UUID) {
	t.Helper()
	kills := g.rows("run.kill", id)
	if len(kills) != 1 {
		t.Fatalf("run.kill rows of %s = %d, want 1", id, len(kills))
	}
	var data map[string]any
	if err := json.Unmarshal(kills[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["cause"] != cause || data["parent_run_id"] != parent.String() {
		t.Errorf("run.kill data of %s = %v, want cause %s under %s", id, data, cause, parent)
	}
}

// Killing the root kills its descendants, the run's own tail first, then the deepest run first. Each descendant's
// row says the system killed it for its parent's kill.
func TestKillCascadesDeepestFirst(t *testing.T) {
	g := newTreeRig(t, nil)

	if code, body := g.killRoot(t); code != http.StatusAccepted || body["teardown"] != nil {
		t.Fatalf("kill = %d %v, want 202 with no teardown note", code, body)
	}
	want := []string{g.ref(g.root), g.ref(g.grand), g.ref(g.child)}
	if got := g.rr.stops(); !slices.Equal(got, want) {
		t.Errorf("sandbox stops = %v, want %v: the run's own tail, then the deepest descendant first", got, want)
	}
	for _, id := range []uuid.UUID{g.root, g.child, g.grand} {
		if st := g.st.state(id); st != types.RunKilled {
			t.Errorf("state of %s = %s, want KILLED", id, st)
		}
	}
	g.wantCause(t, g.child, "parent_killed", g.root)
	g.wantCause(t, g.grand, "parent_killed", g.root)
	if rows := g.rows("run.kill", g.root); len(rows) != 1 {
		t.Errorf("run.kill rows of the root = %d, want 1", len(rows))
	}
}

// A child whose sandbox is still stopping makes the root's kill say so, and the root's confirm writes its success row
// only once the child's stop is confirmed.
func TestKillTreeConfirmWaitsForDescendants(t *testing.T) {
	g := newTreeRig(t, map[string]error{})
	g.rr.errs[g.ref(g.child)] = errStillTerminating

	code, body := g.killRoot(t)
	if code != http.StatusAccepted || body["teardown"] != "confirming" {
		t.Fatalf("kill = %d %v, want 202 with teardown confirming", code, body)
	}
	time.Sleep(100 * time.Millisecond)
	if rows := g.rows("run.kill.confirm", g.root); len(rows) != 0 {
		t.Fatalf("the root's confirm wrote %+v while its child was still stopping", rows)
	}
	g.rr.release(g.ref(g.child))
	deadline := time.Now().Add(5 * time.Second)
	for len(g.rows("run.kill.confirm", g.root)) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	g.srv.WaitBackground()
	// The child's confirm clears its sandbox ref (which frees the root's confirm) before it writes its own row, so
	// the two rows carry no order; the check above holds the root's row back until the child's stop is confirmed.
	if g.auditIndex("run.kill.confirm", g.root, "success") < 0 || g.auditIndex("run.kill.confirm", g.child, "success") < 0 {
		t.Errorf("run.kill.confirm success rows: root %d, child %d; want both written",
			g.auditIndex("run.kill.confirm", g.root, "success"), g.auditIndex("run.kill.confirm", g.child, "success"))
	}
}

// A person's kill of a tree whose stops all answer nil is timed once, at the 202.
func TestKillTreeConfirmedIsTimed(t *testing.T) {
	g := newTreeRig(t, nil)

	if code, body := g.killRoot(t); code != http.StatusAccepted || body["teardown"] != nil {
		t.Fatalf("kill = %d %v, want 202 with no teardown note", code, body)
	}
	if n := killTimeCount(t, g.srv); n != 1 {
		t.Errorf("kill observations = %v, want 1", n)
	}
}

// A child whose stop is queued on its runner leaves the tree unconfirmed: the root's own clean stop is not timed,
// and the 202 still carries no teardown note.
func TestKillTreeQueuedChildIsNotTimed(t *testing.T) {
	g := newTreeRig(t, map[string]error{})
	g.rr.errs[g.ref(g.child)] = fmt.Errorf("offline: %w", runner.ErrPendingOnRunner)

	if code, body := g.killRoot(t); code != http.StatusAccepted || body["teardown"] != nil {
		t.Fatalf("kill = %d %v, want 202 with no teardown note", code, body)
	}
	if n := killTimeCount(t, g.srv); n != 0 {
		t.Errorf("kill observations = %v, want 0", n)
	}
	if kills := g.rows("run.kill", g.child); len(kills) != 1 || !confirmDataHas(kills[0].Data, "sandbox_stop", "queued") {
		t.Errorf("run.kill rows of the child = %+v, want one with sandbox_stop queued", kills)
	}
}

// A root whose own first stop is still terminating and whose later stops succeed, over a child whose stop stays queued
// on its runner: the 202 says confirming, and the root's confirm, held back by the child, writes a failure row and
// the kill is never timed. Only the child keeps the root's confirm from succeeding.
func TestKillTreeConfirmingRootWithQueuedChildIsNotTimed(t *testing.T) {
	g := newTreeRig(t, map[string]error{})
	killConfirmWindow = 300 * time.Millisecond // newTreeRig's cleanup restores the shared value
	g.rr.first = map[string]error{g.ref(g.root): errStillTerminating}
	g.rr.errs[g.ref(g.child)] = fmt.Errorf("offline: %w", runner.ErrPendingOnRunner)

	if code, body := g.killRoot(t); code != http.StatusAccepted || body["teardown"] != "confirming" {
		t.Fatalf("kill = %d %v, want 202 with teardown confirming", code, body)
	}
	g.srv.WaitBackground()
	if g.auditIndex("run.kill.confirm", g.root, "failure") < 0 {
		t.Errorf("run.kill.confirm rows of the root = %+v, want a failure after the window", g.rows("run.kill.confirm", g.root))
	}
	if g.auditIndex("run.kill.confirm", g.root, "success") >= 0 {
		t.Errorf("the root's confirm wrote a success row while its stop was still terminating")
	}
	if n := killTimeCount(t, g.srv); n != 0 {
		t.Errorf("kill observations = %v, want 0", n)
	}
}

// failRevokeFor fails the identity revoke of one run.
type failRevokeFor struct {
	identity.Provider
	id uuid.UUID
}

func (f failRevokeFor) RevokeRun(ctx context.Context, id uuid.UUID) error {
	if id == f.id {
		return fmt.Errorf("the identity store is down")
	}
	return f.Provider.RevokeRun(ctx, id)
}

// endFill ends the root as a member's drive fill ends its own run, and waits for the background work.
func (g *treeRig) endFill(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/me/drives/x/seed", nil)
	g.srv.driveFillEndRun(w, r, &types.UserDrive{}, client.MemberDriveSeedRequest{}, createRunResponse{AgentRun: *g.st.runs[g.root]})
	g.srv.WaitBackground()
	return w
}

// A fill's end whose run's stop is still terminating starts the background confirm, which confirms the later stop; the
// end is not a person's kill, so no kill time is recorded.
func TestDriveFillEndConfirmsATerminatingStop(t *testing.T) {
	g := newTreeRig(t, map[string]error{})
	g.rr.first = map[string]error{g.ref(g.root): errStillTerminating}

	if w := g.endFill(t); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("fill end = %d %s, want 422", w.Code, w.Body.String())
	}
	if rows := g.rows("run.kill.confirm", g.root); len(rows) != 1 || rows[0].Outcome != "success" {
		t.Errorf("run.kill.confirm rows of the root = %+v, want one success", rows)
	}
	if n := killTimeCount(t, g.srv); n != 0 {
		t.Errorf("kill observations = %v, want 0", n)
	}
}

// The confirm also starts when another step of the fill's end failed, and the 500 answer is unchanged.
func TestDriveFillEndConfirmsATerminatingStopAfterAFailedStep(t *testing.T) {
	g := newTreeRig(t, map[string]error{})
	g.srv.cfg.Identity = failRevokeFor{Provider: g.h.idp, id: g.root}
	g.rr.first = map[string]error{g.ref(g.root): errStillTerminating}

	if w := g.endFill(t); w.Code != http.StatusInternalServerError {
		t.Fatalf("fill end = %d %s, want 500", w.Code, w.Body.String())
	}
	if rows := g.rows("run.kill.confirm", g.root); len(rows) != 1 {
		t.Errorf("run.kill.confirm rows of the root = %+v, want one", rows)
	}
	if n := killTimeCount(t, g.srv); n != 0 {
		t.Errorf("kill observations = %v, want 0", n)
	}
}

// A child whose revoke failed is a failed step of the root's kill, named child_runs.
func TestKillTreeFailedChildIsAFailedStep(t *testing.T) {
	g := newTreeRig(t, nil)
	g.srv.cfg.Identity = failRevokeFor{Provider: g.h.idp, id: g.child}

	code, body := g.killRoot(t)
	if code != http.StatusInternalServerError {
		t.Fatalf("kill = %d %v, want 500", code, body)
	}
	steps, _ := body["errors"].([]any)
	if !slices.Contains(steps, any("child_runs")) {
		t.Errorf("errors = %v, want child_runs among them", body["errors"])
	}
	if st := g.st.state(g.grand); st != types.RunKilled {
		t.Errorf("the grandchild is %s, want KILLED though its parent's revoke failed", st)
	}
}

// A kill through killRunCascade that asks for no confirm (a system kill, not a person's) cascades too. The lifetime-cap,
// runner-revoke and sign-in supersede paths call the teardown tail directly and do not: the orphan sweep ends their children.
func TestSystemKillCascades(t *testing.T) {
	g := newTreeRig(t, nil)
	root, _ := g.st.GetRun(context.Background(), g.root)

	applied, data, err := g.srv.killRunCascade(context.Background(), root, types.ActorSystem, "wardynd", nil)
	if err != nil || !applied || len(data) != 0 {
		t.Fatalf("killRunCascade = %v %v %v, want applied with no failed step", applied, data, err)
	}
	for _, id := range []uuid.UUID{g.child, g.grand} {
		if st := g.st.state(id); st != types.RunKilled {
			t.Errorf("state of %s = %s, want KILLED", id, st)
		}
	}
}

// A child whose parent ended without a kill is ended by the sweep.
func TestOrphanSweepEndsChildOfEndedParent(t *testing.T) {
	g := newTreeRig(t, nil)
	g.st.runs[g.root].State = types.RunCompleted

	if err := g.srv.sweepOrphanChildRuns(context.Background()); err != nil {
		t.Fatalf("sweepOrphanChildRuns: %v", err)
	}
	if st := g.st.state(g.child); st != types.RunKilled {
		t.Errorf("the child is %s, want KILLED", st)
	}
	g.wantCause(t, g.child, "parent_ended", g.root)
}

// pagedTreeStore is treeStore paging its orphans one a page in order, as store.PG pages them, and recording the
// cursor each pass asked from.
type pagedTreeStore struct {
	*treeStore
	order  []uuid.UUID
	afters []*store.SweepCursor
}

func (s *pagedTreeStore) OrphanChildRunsAfter(ctx context.Context, after *store.SweepCursor, _ int) ([]types.AgentRun, *store.SweepCursor, error) {
	s.afters = append(s.afters, after)
	i := 0
	if after != nil {
		i = slices.Index(s.order, after.ID) + 1
	}
	if i >= len(s.order) {
		return nil, nil, nil
	}
	run, err := s.GetRun(ctx, s.order[i])
	if err != nil || i == len(s.order)-1 {
		return []types.AgentRun{run}, nil, err
	}
	return []types.AgentRun{run}, &store.SweepCursor{ID: run.ID}, nil
}

// The orphan sweep reads on from where its last pass stopped: a run whose end fails is passed over on the next pass,
// so a newer orphan is ended; after the last page the sweep starts from the oldest again, and a pass whose ctx ended
// keeps its position.
func TestOrphanSweepPagesPastAStuckRun(t *testing.T) {
	g := newTreeRig(t, nil)
	stuck, newer := g.child, uuid.New()
	g.st.runs[newer] = &types.AgentRun{ID: newer, State: types.RunRunning, SandboxRef: g.ref(newer), ParentRunID: &g.root, ChildDepth: 1}
	g.st.runs[g.root].State = types.RunCompleted
	g.rr.errs[g.ref(stuck)] = errors.New("the runner is away")
	ps := &pagedTreeStore{treeStore: g.st, order: []uuid.UUID{stuck, newer}}
	cfg := baseTestConfig(g.h, ps)
	cfg.Runner = g.rr
	srv := New(cfg)

	_ = srv.sweepOrphanChildRuns(context.Background()) // the stuck run's page
	if err := srv.sweepOrphanChildRuns(context.Background()); err != nil {
		t.Fatalf("the second pass: %v", err)
	}
	if st := g.st.state(newer); st != types.RunKilled {
		t.Errorf("the newer orphan is %s after two passes, want KILLED", st)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = srv.sweepOrphanChildRuns(ctx)
	_ = srv.sweepOrphanChildRuns(context.Background())
	a := ps.afters
	if len(a) != 4 || a[0] != nil || a[1] == nil || a[1].ID != stuck || a[2] != nil || a[3] != nil {
		t.Errorf("cursors asked from = %v, want none, the stuck run, then none twice (a pass whose ctx ended keeps its position)", a)
	}
}

// A child run is not revived once a run above it has ended.
func TestReviveRefusedUnderEndedAncestor(t *testing.T) {
	g := newTreeRig(t, nil)
	grand, _ := g.st.GetRun(context.Background(), g.grand)
	ctx := context.Background()

	if refused := g.srv.reviveUnderEndedAncestor(ctx, grand); refused != nil {
		t.Fatalf("a child under live runs was refused: %+v", refused)
	}
	g.st.runs[g.root].State = types.RunCompleted
	refused := g.srv.reviveUnderEndedAncestor(ctx, grand)
	if refused == nil || refused.status != http.StatusConflict || refused.reason != reasonReviveParentEnded {
		t.Fatalf("a child under an ended ancestor = %+v, want 409 %s", refused, reasonReviveParentEnded)
	}
	root, _ := g.st.GetRun(ctx, g.root)
	if refused := g.srv.reviveUnderEndedAncestor(ctx, root); refused != nil {
		t.Errorf("a first run was refused: %+v", refused)
	}
}

// A descendants read that fails is a failed step of the kill, and a confirm that cannot read them tries again.
func TestKillTreeReadFailureIsAFailedStep(t *testing.T) {
	g := newTreeRig(t, nil)
	srv := New(baseTestConfig(g.h, &readFailsTreeStore{treeStore: g.st}))
	root, _ := g.st.GetRun(context.Background(), g.root)

	data := srv.killDescendants(context.Background(), root, nil)
	if data["child_runs"] != "read the child runs" {
		t.Errorf("killData = %v, want a child_runs step naming the read", data)
	}
	if err := srv.confirmDescendantsGone(context.Background(), root); !errors.Is(err, errKillConfirmBusy) {
		t.Errorf("confirmDescendantsGone = %v, want the busy error so the confirm retries", err)
	}
}

type readFailsTreeStore struct{ *treeStore }

func (s *readFailsTreeStore) RunLiveDescendants(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return nil, fmt.Errorf("the store is down")
}

// A parent that reached its own end stays RUNNING with lost_reason ended; its child is orphaned all the same.
func TestOrphanSweepEndsChildOfParentThatReachedItsEnd(t *testing.T) {
	g := newTreeRig(t, nil)
	at := time.Now()
	g.st.runs[g.root].LostAt, g.st.runs[g.root].LostReason = &at, types.LostEnded

	if err := g.srv.sweepOrphanChildRuns(context.Background()); err != nil {
		t.Fatalf("sweepOrphanChildRuns: %v", err)
	}
	if st := g.st.state(g.child); st != types.RunKilled {
		t.Errorf("the child is %s, want KILLED", st)
	}
	g.wantCause(t, g.child, "parent_ended", g.root)
}

// A child run is not revived under an ancestor that reached its own end though it is still RUNNING.
func TestReviveRefusedUnderAncestorThatReachedItsEnd(t *testing.T) {
	g := newTreeRig(t, nil)
	at := time.Now()
	g.st.runs[g.child].LostAt, g.st.runs[g.child].LostReason = &at, types.LostEnded
	grand, _ := g.st.GetRun(context.Background(), g.grand)

	refused := g.srv.reviveUnderEndedAncestor(context.Background(), grand)
	if refused == nil || refused.status != http.StatusConflict || refused.reason != reasonReviveParentEnded {
		t.Fatalf("a child under an ancestor that reached its end = %+v, want 409 %s", refused, reasonReviveParentEnded)
	}
}

// staleKidsTreeStore lists every live descendant as PENDING while it has moved on, as a read that a dispatch claim
// overtakes does.
type staleKidsTreeStore struct{ *treeStore }

func (s *staleKidsTreeStore) RunLiveDescendants(ctx context.Context, id uuid.UUID) ([]types.AgentRun, error) {
	kids, err := s.treeStore.RunLiveDescendants(ctx, id)
	for i := range kids {
		kids[i].State = types.RunPending
	}
	return kids, err
}

// A descendant that moved between the descendants read and its claim is read again and killed, not left live under a
// kill that answered 202.
func TestKillTreeDescendantThatMovedIsKilled(t *testing.T) {
	g := newTreeRig(t, nil)
	cfg := baseTestConfig(g.h, &staleKidsTreeStore{treeStore: g.st})
	cfg.Runner = g.rr
	g.srv = New(cfg)

	code, body := g.killRoot(t)
	if code != http.StatusAccepted {
		t.Fatalf("kill = %d %v, want 202", code, body)
	}
	for _, id := range []uuid.UUID{g.child, g.grand} {
		if st := g.st.state(id); st != types.RunKilled {
			t.Errorf("state of %s = %s, want KILLED though the read listed it PENDING", id, st)
		}
	}
}
