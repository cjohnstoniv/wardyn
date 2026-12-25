// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// holdRunner is a runner whose proxies answer from answer: n is nil for a read and the narrowing for a push. It
// records every push by ref.
type holdRunner struct {
	*fakeRunner
	mu     sync.Mutex
	answer func(ref string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error)
	pushed map[string][]runner.ProxyNarrowing
	block  bool // a push waits for its context to end, as a runner that does not answer does
}

var _ runner.ProxyNarrower = (*holdRunner)(nil)

func (r *holdRunner) ProxyNarrowState(_ context.Context, ref string) (runner.ProxyNarrowState, error) {
	return r.answer(ref, nil)
}

func (r *holdRunner) NarrowProxy(ctx context.Context, ref string, n runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
	r.mu.Lock()
	if r.pushed == nil {
		r.pushed = map[string][]runner.ProxyNarrowing{}
	}
	r.pushed[ref] = append(r.pushed[ref], n)
	r.mu.Unlock()
	if r.block {
		<-ctx.Done()
		return runner.ProxyNarrowState{}, ctx.Err()
	}
	return r.answer(ref, &n)
}

// echoHold is a proxy that takes a hold and echoes it.
func echoHold(_ string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
	st := runner.ProxyNarrowState{Holds: true}
	if n != nil {
		st.BudgetHold = n.BudgetHold
	}
	return st, nil
}

func TestHoldConfirmed(t *testing.T) {
	t0 := time.Now().Add(time.Hour).UTC()
	held := func(cause string, until time.Time) runner.ProxyNarrowState {
		return runner.ProxyNarrowState{Holds: true, BudgetHold: &proxy.BudgetHold{Cause: cause, Until: until}}
	}
	forLife := proxy.BudgetHold{Cause: proxy.BudgetHoldTree}
	until := proxy.BudgetHold{Cause: proxy.BudgetHoldTree, Until: t0}
	for name, tc := range map[string]struct {
		st     runner.ProxyNarrowState
		pushed proxy.BudgetHold
		want   bool
	}{
		"no echo":                    {runner.ProxyNarrowState{Holds: true}, forLife, false},
		"a state alone is no echo":   {runner.ProxyNarrowState{Holds: true, ConfigSHA256: "x"}, forLife, false},
		"life, echoed for life":      {held(proxy.BudgetHoldTree, time.Time{}), forLife, true},
		"life, echoed a time":        {held(proxy.BudgetHoldTree, t0), forLife, false},
		"a time, echoed for life":    {held(proxy.BudgetHoldTree, time.Time{}), until, true},
		"a time, echoed the same":    {held(proxy.BudgetHoldTree, t0), until, true},
		"a time, echoed a later one": {held(proxy.BudgetHoldTree, t0.Add(time.Minute)), until, true},
		"a time, echoed an earlier":  {held(proxy.BudgetHoldTree, t0.Add(-time.Minute)), until, false},
		"another cause":              {held("other", time.Time{}), forLife, false},
	} {
		if got := holdConfirmed(tc.st, tc.pushed); got != tc.want {
			t.Errorf("%s: holdConfirmed = %v, want %v", name, got, tc.want)
		}
	}
}

func TestProbeTreeHolds(t *testing.T) {
	root := childLiveParent()
	root.SandboxRef = "ref-root"
	parent := childLiveParent()
	parent.SandboxRef = "ref-parent"
	serve := func(answer func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error)) *Server {
		return &Server{cfg: Config{Runner: &holdRunner{fakeRunner: &fakeRunner{}, answer: answer}}}
	}
	failing := func(err error) *Server {
		return serve(func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
			return runner.ProxyNarrowState{}, err
		})
	}
	for name, tc := range map[string]struct {
		s      *Server
		root   types.AgentRun
		status int
		reason string
	}{
		"no narrowing runner": {&Server{cfg: Config{}}, root, http.StatusConflict, reasonChildRunBudgetUnsupported},
		"not offered":         {failing(runner.ErrNarrowNotOffered), root, http.StatusConflict, reasonChildRunBudgetUnsupported},
		"unsupported":         {failing(runner.ErrNarrowUnsupported), root, http.StatusConflict, reasonChildRunBudgetUnsupported},
		"no holds": {serve(func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
			return runner.ProxyNarrowState{}, nil
		}), root, http.StatusConflict, reasonChildRunBudgetUnsupported},
		"not listening":          {failing(runner.ErrNarrowNotListening), root, http.StatusServiceUnavailable, reasonChildRunBudgetUnavailable},
		"not sent":               {failing(runner.ErrNarrowNotSent), root, http.StatusServiceUnavailable, reasonChildRunBudgetUnavailable},
		"uncertain":              {failing(runner.ErrNarrowUncertain), root, http.StatusServiceUnavailable, reasonChildRunBudgetUnavailable},
		"any other error":        {failing(errors.New("boom")), root, http.StatusServiceUnavailable, reasonChildRunBudgetUnavailable},
		"no sandbox":             {serve(echoHold), types.AgentRun{ID: uuid.New()}, http.StatusServiceUnavailable, reasonChildRunBudgetUnavailable},
		"both take a hold":       {serve(echoHold), root, 0, ""},
		"the root is the parent": {serve(echoHold), parent, 0, ""},
	} {
		p := parent
		if name == "the root is the parent" {
			p = tc.root
		}
		status, reason, msg := tc.s.probeTreeHolds(context.Background(), tc.root, p)
		if status != tc.status || reason != tc.reason || (status != 0) != (msg != "") {
			t.Errorf("%s: probeTreeHolds = %d %q %q, want %d %q", name, status, reason, msg, tc.status, tc.reason)
		}
	}
	// The parent is asked too, not only the root.
	s := serve(func(ref string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		if ref == "ref-parent" {
			return runner.ProxyNarrowState{}, runner.ErrNarrowNotListening
		}
		return echoHold(ref, n)
	})
	if status, reason, _ := s.probeTreeHolds(context.Background(), root, parent); status != http.StatusServiceUnavailable || reason != reasonChildRunBudgetUnavailable {
		t.Errorf("a parent that cannot be asked = %d %q, want 503 %s", status, reason, reasonChildRunBudgetUnavailable)
	}
	if status, _, _ := s.probeTreeHolds(context.Background(), root, root); status != 0 {
		t.Errorf("a root that takes a hold, as its own parent = %d, want 0", status)
	}
	// A root that has ended has no proxy to ask: the live parent is asked in its place, and only it.
	asked := map[string]int{}
	s = serve(func(ref string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		asked[ref]++
		if ref == "ref-root" {
			return runner.ProxyNarrowState{}, runner.ErrNarrowNotListening
		}
		return echoHold(ref, n)
	})
	ended := root
	ended.State = types.RunKilled
	if status, reason, _ := s.probeTreeHolds(context.Background(), ended, parent); status != 0 {
		t.Errorf("a child under an ended root with a live parent = %d %q, want 0", status, reason)
	}
	if asked["ref-root"] != 0 || asked["ref-parent"] != 1 {
		t.Errorf("an ended root's probe asked %v, want the parent once and the root never", asked)
	}
	// The parent that cannot hold still refuses it.
	s = failing(runner.ErrNarrowNotOffered)
	if status, reason, _ := s.probeTreeHolds(context.Background(), ended, parent); status != http.StatusConflict || reason != reasonChildRunBudgetUnsupported {
		t.Errorf("an ended root and a parent that cannot hold = %d %q, want 409 %s", status, reason, reasonChildRunBudgetUnsupported)
	}
}

// A child under a root with a remainder starts only where both proxies hold, and its own token ceiling is the
// smaller of the owner's and the remainder.
func TestChildRunUnderRootBudgetGetsRemainder(t *testing.T) {
	parent := childLiveParent()
	parent.SandboxRef = "ref-parent"
	pc := childRunParentConfig{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 1000}}
	fake := &childFakeStore{tokens: 400}
	s := &Server{cfg: Config{Store: fake, Runner: &holdRunner{fakeRunner: &fakeRunner{}, answer: echoHold}}}
	for name, tc := range map[string]struct{ own, want int }{
		"no owner budget":     {0, 600},
		"a smaller own one":   {300, 300},
		"a larger own one":    {900, 600},
		"the remainder alone": {600, 600},
	} {
		cc := &childRunCreate{parent: parent}
		cc.ceiling.Limits.MaxRunModelTokens = tc.own
		if refusal := s.childRunTreeBudget(context.Background(), fake, cc, pc); refusal != nil {
			t.Fatalf("%s: refused: %+v", name, refusal)
		}
		if got := cc.ceiling.Limits.MaxRunModelTokens; got != tc.want {
			t.Errorf("%s: the child's token ceiling = %d, want %d", name, got, tc.want)
		}
		// The ceiling reaches the dispatch: the proxy config the child's run is given carries the same max_tokens.
		cc.ceiling.Unit = &ResolvedUnit{ID: uuid.New(), Name: "Contractors"}
		d := ceilingForDispatch(cc.ceiling, adoEntraUngraded(), bedrockCredUngraded())
		if got := d.modelBudget.proxyConfig(); got == nil || got.MaxTokens != int64(tc.want) {
			t.Errorf("%s: the dispatch's proxy config budget = %+v, want max_tokens %d", name, got, tc.want)
		}
	}
	// The first run's budget is kept for the tree's hold, and not for a child that was refused.
	if fake.keptRootMax != 1000 {
		t.Errorf("the budget kept on the ledger = %d, want 1000", fake.keptRootMax)
	}
	fake.keptRootMax = 0
	// A proxy that does not take a hold refuses the child, and leaves the ceiling as it was.
	s.cfg.Runner = &holdRunner{fakeRunner: &fakeRunner{}, answer: func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		return runner.ProxyNarrowState{}, nil
	}}
	cc := &childRunCreate{parent: parent}
	wantChildRefusal(t, "no holds", s.childRunTreeBudget(context.Background(), fake, cc, pc), http.StatusConflict, reasonChildRunBudgetUnsupported)
	if cc.ceiling.Limits.MaxRunModelTokens != 0 || fake.keptRootMax != 0 {
		t.Errorf("a refused child's ceiling = %d, kept budget = %d, want both untouched", cc.ceiling.Limits.MaxRunModelTokens, fake.keptRootMax)
	}
	// A budget that cannot be kept refuses the child: its hold would be lost when the first run ends.
	s.cfg.Runner = &holdRunner{fakeRunner: &fakeRunner{}, answer: echoHold}
	fake.rootMaxErr = errors.New("down")
	wantChildRefusal(t, "a budget that cannot be kept", s.childRunTreeBudget(context.Background(), fake, &childRunCreate{parent: parent}, pc),
		http.StatusServiceUnavailable, reasonChildRunParentUnreadable)
}

// treeHoldRig is a tree of runs on a real Postgres under a first run with a token budget.
type treeHoldRig struct {
	h    *harness
	srv  *Server
	pg   store.PG
	rn   *holdRunner
	root types.AgentRun
	// owner, when set, is the runner every run of the tree is on.
	owner *types.Runner
}

func newTreeHoldRig(t *testing.T, rootBudget int64) *treeHoldRig {
	t.Helper()
	return newTreeHoldRigOn(t, store.NewPG(throwawayPGPool(t)), rootBudget, nil, nil)
}

// newTreeHoldRigOn is newTreeHoldRig on pg. With owner set, every run it stores is that runner's, so the runner can
// spool rows for it (tweak edits the server's config).
func newTreeHoldRigOn(t *testing.T, pg store.PG, rootBudget int64, owner *types.Runner, tweak func(*Config)) *treeHoldRig {
	t.Helper()
	h := newHarness(t)
	cfg := baseTestConfig(h, pg)
	cfg.RunConfigKey = make([]byte, 32)
	rn := &holdRunner{fakeRunner: &fakeRunner{}, answer: echoHold}
	cfg.Runner = rn
	if tweak != nil {
		tweak(&cfg)
	}
	srv := New(cfg)
	r := &treeHoldRig{h: h, srv: srv, pg: pg, rn: rn, owner: owner}
	r.root = r.run(t, nil, true)
	cfgJSON, err := json.Marshal(map[string]any{"model_budget": map[string]any{"max_tokens": rootBudget}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.storeRunProxyConfig(context.Background(), r.root.ID, cfgJSON); err != nil {
		t.Fatalf("store the first run's proxy config: %v", err)
	}
	return r
}

// run stores a run under parent (nil for a first run), with a sandbox when sandbox is set. A first run is RUNNING;
// a child is RUNNING with a sandbox and PENDING without one.
func (r *treeHoldRig) run(t *testing.T, parent *types.AgentRun, sandbox bool) types.AgentRun {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	run := types.AgentRun{ID: uuid.New(), State: types.RunRunning, CreatedBy: "sub-owner", Agent: "claude-code",
		ConfinementClass: types.CC2, RunnerTarget: "docker", CreatedAt: now, UpdatedAt: now}
	if r.owner != nil {
		run.RunnerID, run.CreatedBy, run.Placement, run.EvidenceSource = &r.owner.ID, r.owner.Owner, types.PlacementLocal, types.RunEvidenceRunnerAsserted
	}
	if parent != nil {
		(&childRunCreate{parent: *parent, ancestors: nil}).stamp(&run)
		if !sandbox {
			run.State = types.RunPending
		}
	}
	run, err := r.pg.CreateRun(ctx, run)
	if err != nil {
		t.Fatalf("create a run: %v", err)
	}
	if sandbox {
		run.SandboxRef = "ref-" + run.ID.String()
		if err := r.pg.SetSandboxRef(ctx, run.ID, run.SandboxRef); err != nil {
			t.Fatalf("set the sandbox ref: %v", err)
		}
	}
	return run
}

// spend stores a counted model call of n tokens for run, charging its tree's ledger.
func (r *treeHoldRig) spend(t *testing.T, run types.AgentRun, n int64) {
	t.Helper()
	u := egress.ModelUsage{CallID: uuid.New(), Vendor: "anthropic", State: "counted", Input: n}
	if ok, err := r.pg.InsertModelUsage(context.Background(), run.ID, u, "", time.Now(), ""); err != nil || !ok {
		t.Fatalf("store usage: %v %v", ok, err)
	}
}

func (r *treeHoldRig) state(t *testing.T, id uuid.UUID) types.RunState {
	t.Helper()
	run, err := r.pg.GetRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return run.State
}

func (r *treeHoldRig) pushes(ref string) int {
	r.rn.mu.Lock()
	defer r.rn.mu.Unlock()
	return len(r.rn.pushed[ref])
}

// wantKilledUnconfirmed checks the run is KILLED and that its kill row names the unconfirmed hold.
func (r *treeHoldRig) wantKilledUnconfirmed(t *testing.T, what string, run types.AgentRun) {
	t.Helper()
	if got := r.state(t, run.ID); got != types.RunKilled {
		t.Errorf("%s: state = %s, want KILLED", what, got)
	}
	for _, ev := range r.h.audit.snapshot() {
		if ev.RunID != nil && *ev.RunID == run.ID && ev.Action == "run.kill" && strings.Contains(string(ev.Data), causeBudgetHoldUnconfirmed) {
			return
		}
	}
	t.Errorf("%s: no run.kill row names cause %s", what, causeBudgetHoldUnconfirmed)
}

func TestHoldTreeIfSpentPushesEveryLiveRun(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	a := r.run(t, &r.root, true)
	b := r.run(t, &r.root, true)
	r.spend(t, a, 1000)
	r.srv.holdTree(context.Background(), a.ID)
	for name, run := range map[string]types.AgentRun{"the root": r.root, "a child": a, "another child": b} {
		if r.pushes(run.SandboxRef) != 1 {
			t.Errorf("%s was pushed %d times, want once", name, r.pushes(run.SandboxRef))
		}
		if got := r.state(t, run.ID); got != types.RunRunning {
			t.Errorf("%s: state = %s, want it still RUNNING", name, got)
		}
	}
	if ev := findAudit(r.h.audit.snapshot(), b.ID, "run.budget.hold", "success"); ev == nil {
		t.Error("no run.budget.hold success row for a held child")
	}

	// A proxy that echoes nothing, and one that echoes an earlier until, are killed.
	r = newTreeHoldRig(t, 1000)
	silent, early, held := r.run(t, &r.root, true), r.run(t, &r.root, true), r.run(t, &r.root, true)
	r.rn.answer = func(ref string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		switch ref {
		case silent.SandboxRef:
			return runner.ProxyNarrowState{Holds: true}, nil
		case early.SandboxRef:
			return runner.ProxyNarrowState{Holds: true, BudgetHold: &proxy.BudgetHold{Cause: proxy.BudgetHoldTree, Until: time.Now().Add(-time.Hour)}}, nil
		}
		return echoHold(ref, n)
	}
	r.spend(t, held, 1000)
	r.srv.holdTree(context.Background(), held.ID)
	r.wantKilledUnconfirmed(t, "a proxy with no echo", silent)
	r.wantKilledUnconfirmed(t, "a proxy echoing an until", early)
	if got := r.state(t, held.ID); got != types.RunRunning {
		t.Errorf("a proxy that echoes: state = %s, want RUNNING", got)
	}
	if ev := findAudit(r.h.audit.snapshot(), silent.ID, "run.budget.hold", "failure"); ev == nil {
		t.Error("no run.budget.hold failure row for the run that did not confirm")
	}
}

func TestHoldTreeIfSpentBelowBudgetDoesNothing(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	child := r.run(t, &r.root, true)
	r.spend(t, child, 999)
	r.srv.holdTree(context.Background(), child.ID)
	if r.pushes(child.SandboxRef) != 0 || r.pushes(r.root.SandboxRef) != 0 {
		t.Errorf("a tree under its budget was pushed %d and %d times, want none", r.pushes(child.SandboxRef), r.pushes(r.root.SandboxRef))
	}
}

func TestHoldTreeKillsRunWithoutSandbox(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	started := r.run(t, &r.root, true)
	pending := r.run(t, &r.root, false)
	r.spend(t, started, 1000)
	r.srv.holdTree(context.Background(), started.ID)
	r.wantKilledUnconfirmed(t, "a pending child with no sandbox", pending)
	if ev := findAudit(r.h.audit.snapshot(), pending.ID, "run.budget.hold", "failure"); ev == nil || !strings.Contains(string(ev.Data), "no sandbox to hold") {
		t.Errorf("the pending child's failure row = %+v, want the reason no sandbox to hold", ev)
	}
	if n := len(r.rn.pushed); n != 2 || r.pushes(started.SandboxRef) != 1 || r.pushes(r.root.SandboxRef) != 1 {
		t.Errorf("pushes = %v, want one each for the root and the started child and none for the pending one", r.rn.pushed)
	}
}

// A child whose row commits after a hold listed its tree is held once its create returns, so it does not start
// unheld: the joined child alone is pushed, and one with no sandbox yet is killed as the tree's hold kills it. Under
// the budget nothing is pushed.
func TestHoldJoinedRunHoldsAChildTheTreeHoldMissed(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	spender := r.run(t, &r.root, true)
	r.spend(t, spender, 999)
	joined := r.run(t, &r.root, true)
	r.srv.holdJoinedRun(context.Background(), joined.ID)
	if n := r.pushes(joined.SandboxRef); n != 0 {
		t.Fatalf("a child joining a tree under its budget was pushed %d times, want none", n)
	}
	r.spend(t, spender, 1)
	r.srv.holdJoinedRun(context.Background(), joined.ID)
	r.wantHeld(t, "a child that joined a spent tree", joined)
	if r.pushes(spender.SandboxRef) != 0 || r.pushes(r.root.SandboxRef) != 0 {
		t.Errorf("pushes = %v, want the joined child's alone", r.rn.pushed)
	}
	pending := r.run(t, &r.root, false)
	r.srv.holdJoinedRun(context.Background(), pending.ID)
	r.wantKilledUnconfirmed(t, "a joined child with no sandbox", pending)
}

// A first run with no child alive is held by its own proxy once its own usage reaches its budget: nothing is pushed
// to it and it is not killed, whatever its substrate answers.
func TestHoldTreeLeavesASoloRunAtItsOwnBudget(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	r.rn.answer = func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		return runner.ProxyNarrowState{}, runner.ErrNarrowNotOffered
	}
	r.spend(t, r.root, 1000)
	r.srv.holdTree(context.Background(), r.root.ID)
	if got := r.state(t, r.root.ID); got != types.RunRunning || len(r.rn.pushed) != 0 {
		t.Errorf("a solo run at its own budget: state %s, pushes %v; want RUNNING and none", got, r.rn.pushed)
	}
}

// A first run that runs alone at its own budget is held once a revive has replaced its proxy, whose count can miss an
// answer stored during the swap. A proxy that does not confirm leaves the run running.
func TestHoldTreeHoldsASoloRunWhoseProxyWasReplaced(t *testing.T) {
	for name, answer := range map[string]func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error){
		"confirmed": echoHold,
		"unconfirmed": func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
			return runner.ProxyNarrowState{}, runner.ErrNarrowNotOffered
		},
	} {
		r := newTreeHoldRig(t, 1000)
		r.rn.answer = answer
		if _, err := r.pg.AdvanceRunPolicyGeneration(context.Background(), r.root.ID, store.PolicySlot{Generation: 1}, "d", nil, "jti", nil); err != nil {
			t.Fatal(err)
		}
		r.spend(t, r.root, 999)
		r.srv.holdTree(context.Background(), r.root.ID)
		if n := r.pushes(r.root.SandboxRef); n != 0 {
			t.Fatalf("%s: a run under its budget was pushed %d times, want none", name, n)
		}
		r.spend(t, r.root, 1)
		r.srv.holdTree(context.Background(), r.root.ID)
		r.wantHeld(t, name, r.root)
	}
}

// A child run whose own token budget is below its tree's is held at its own once a revive has replaced its proxy: the
// child alone, and not while its first proxy still counts for it. A proxy that does not confirm leaves it running.
func TestHoldTreeHoldsAChildAtItsOwnBudgetOnceItsProxyWasReplaced(t *testing.T) {
	ctx := context.Background()
	for name, answer := range map[string]func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error){
		"confirmed": echoHold,
		"unconfirmed": func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
			return runner.ProxyNarrowState{}, runner.ErrNarrowNotOffered
		},
	} {
		r := newTreeHoldRig(t, 1000)
		r.rn.answer = answer
		first, replaced := r.run(t, &r.root, true), r.run(t, &r.root, true)
		for _, c := range []types.AgentRun{first, replaced} {
			if err := r.srv.storeRunProxyConfig(ctx, c.ID, []byte(`{"model_budget":{"max_tokens":100}}`)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.pg.AdvanceRunPolicyGeneration(ctx, replaced.ID, store.PolicySlot{Generation: 1}, "d", nil, "jti", nil); err != nil {
			t.Fatal(err)
		}
		r.spend(t, first, 100)
		r.srv.holdTree(ctx, first.ID)
		r.spend(t, replaced, 99)
		r.srv.holdTree(ctx, replaced.ID)
		if len(r.rn.pushed) != 0 {
			t.Fatalf("%s: pushes = %v, want none yet", name, r.rn.pushed)
		}
		r.spend(t, replaced, 1)
		r.srv.holdTree(ctx, replaced.ID)
		r.wantHeld(t, name, replaced)
		if len(r.rn.pushed) != 1 {
			t.Errorf("%s: pushes = %v, want the replaced child's alone", name, r.rn.pushed)
		}
	}
}

// A tree's runs are on a runner that spools their usage, and the first run has a token budget. The fixture is the
// replay tests' (a claimed runner, a spool for the run it holds): its run is swapped for a child of the first run.
func newSpoolTreeRig(t *testing.T, rootBudget int64) (*treeHoldRig, *replayFixture, types.AgentRun) {
	t.Helper()
	f := newReplayFixture(t, false)
	r := newTreeHoldRigOn(t, f.pg, rootBudget, &f.runner, func(c *Config) {
		c.RunnerAuditPrepare = func(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) { return ev, nil }
	})
	child := r.run(t, &r.root, true)
	spool, err := runnerspool.Open(filepath.Join(t.TempDir(), "spool"), child.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { spool.Close() })
	f.srv, f.run, f.spool = r.srv, child, spool
	return r, f, child
}

func (r *treeHoldRig) wantHeld(t *testing.T, what string, runs ...types.AgentRun) {
	t.Helper()
	for _, run := range runs {
		if n := r.pushes(run.SandboxRef); n != 1 {
			t.Errorf("%s: %s was pushed %d times, want once", what, run.ID, n)
		}
		if got := r.state(t, run.ID); got != types.RunRunning {
			t.Errorf("%s: %s state = %s, want RUNNING", what, run.ID, got)
		}
	}
}

// A spooled usage row that crosses the budget when a runner replays it holds the tree like a direct one: the row
// goes through the replay path itself, and the hold follows.
func TestHoldTreeAfterSpoolReplay(t *testing.T) {
	r, f, child := newSpoolTreeRig(t, 1000)
	ctx := context.Background()
	if err := f.srv.DecisionIngestFromRunner(ctx, f.runner.ID, f.usageEvent(t, anthropicCall(400, 0))); err != nil {
		t.Fatal(err)
	}
	r.srv.WaitBackground()
	if len(r.rn.pushed) != 0 {
		t.Fatalf("a replayed row under the budget pushed %v, want nothing", r.rn.pushed)
	}
	if err := f.srv.DecisionIngestFromRunner(ctx, f.runner.ID, f.usageEvent(t, anthropicCall(600, 0))); err != nil {
		t.Fatal(err)
	}
	r.srv.WaitBackground()
	r.wantHeld(t, "after a replayed row", child, r.root)
}

// A usage row a run's proxy posts directly holds the tree the same way.
func TestHoldTreeAfterDirectUsageRow(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	child := r.run(t, &r.root, true)
	u := anthropicCall(1000, 0)
	w := httptest.NewRecorder()
	r.srv.ingestModelUsage(w, httptest.NewRequest(http.MethodPost, "/", nil), child.ID, &u, "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("the usage row answered %d, want 202", w.Code)
	}
	r.srv.WaitBackground()
	r.wantHeld(t, "after a posted row", child, r.root)
}

// A call whose store committed but whose tree hold never ran (the server stopped first) is held when the proxy retries
// the call or the runner replays its row: the retry stores nothing, and the hold is asked again.
func TestHoldTreeAfterARetriedStoredCall(t *testing.T) {
	t.Run("posted", func(t *testing.T) {
		r := newTreeHoldRig(t, 1000)
		child := r.run(t, &r.root, true)
		u := anthropicCall(1000, 0)
		if ok, err := r.pg.InsertModelUsage(context.Background(), child.ID, u, "", time.Now(), ""); err != nil || !ok {
			t.Fatalf("store the call: %v %v", ok, err)
		}
		w := httptest.NewRecorder()
		r.srv.ingestModelUsage(w, httptest.NewRequest(http.MethodPost, "/", nil), child.ID, &u, "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("the retried call answered %d, want 202", w.Code)
		}
		r.srv.WaitBackground()
		r.wantHeld(t, "after a retried call", child, r.root)
	})
	t.Run("spooled", func(t *testing.T) {
		r, f, child := newSpoolTreeRig(t, 1000)
		ctx := context.Background()
		ev := f.usageEvent(t, anthropicCall(1000, 0))
		var row runnerspool.Record
		if err := json.Unmarshal(ev.Data, &row); err != nil {
			t.Fatal(err)
		}
		if first, stored, err := f.pg.IngestRunnerDecisionUsage(ctx, f.runner.ID, row, r.srv.cfg.RunnerAuditPrepare); err != nil || !first || !stored {
			t.Fatalf("store the row: first %v stored %v err %v", first, stored, err)
		}
		if err := f.srv.DecisionIngestFromRunner(ctx, f.runner.ID, ev); err != nil {
			t.Fatal(err)
		}
		r.srv.WaitBackground()
		r.wantHeld(t, "after a replayed row", child, r.root)
	})
}

// A hold asked for while one runs is pushed once more when that one ends: a first run revived after the running push
// listed the tree is held by the push that follows.
func TestHoldTreeAskedForDuringAPushRunsOnceMore(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	child := r.run(t, &r.root, true)
	r.lose(t, r.root, false, false)
	r.spend(t, child, 1000)
	pushing, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	r.rn.answer = func(ref string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		first.Do(func() { close(pushing); <-release })
		return echoHold(ref, n)
	}
	r.srv.holdTreeIfSpent(child.ID)
	<-pushing
	if _, err := r.pg.Pool.Exec(context.Background(), `UPDATE agent_runs SET lost_at = NULL WHERE id = $1`, r.root.ID); err != nil {
		t.Fatal(err)
	}
	r.srv.holdTree(context.Background(), r.root.ID)
	r.srv.holdTree(context.Background(), r.root.ID)
	close(release)
	r.srv.WaitBackground()
	if root, c := r.pushes(r.root.SandboxRef), r.pushes(child.SandboxRef); root != 1 || c != 2 {
		t.Errorf("pushes: the revived first run %d, its child %d; want 1 and 2", root, c)
	}
}

// A push that outlasts its time is not left to the runs behind it: the first run waits for an answer that never
// comes, and every run in the tree is then killed rather than pushed to, on a context the expired one cannot cut.
func TestHoldTreeKillsEveryRunWhenThePushRunsOut(t *testing.T) {
	old := treeHoldTimeout
	treeHoldTimeout = 2 * time.Second
	t.Cleanup(func() { treeHoldTimeout = old })
	r := newTreeHoldRig(t, 1000)
	a, b := r.run(t, &r.root, true), r.run(t, &r.root, true)
	r.rn.block = true
	r.spend(t, a, 1000)
	r.srv.holdTreeIfSpent(a.ID)
	r.srv.WaitBackground()
	for name, run := range map[string]types.AgentRun{"a child": a, "another child": b, "the first run": r.root} {
		r.wantKilledUnconfirmed(t, name, run)
		if ev := findAudit(r.h.audit.snapshot(), run.ID, "run.budget.hold", "failure"); ev == nil {
			t.Errorf("%s: no run.budget.hold failure row", name)
		}
	}
	if n := len(r.rn.pushed); n != 1 {
		t.Errorf("pushes = %v, want only the first run's push, before the time ran out", r.rn.pushed)
	}
}

// A child read as PENDING that starts before the kill lands is still killed: the kill follows it into STARTING.
func TestHoldTreeKillFollowsAStartAfterTheRead(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	read := r.run(t, &r.root, false)
	if ok, err := r.pg.UpdateRunStateIf(context.Background(), read.ID, types.RunPending, types.RunStarting); err != nil || !ok {
		t.Fatalf("start the child: %v %v", ok, err)
	}
	r.srv.holdTreeFailed(context.Background(), read, r.root.ID, "no sandbox to hold")
	r.wantKilledUnconfirmed(t, "a child that started after it was read", read)
}

// A first run whose children have all ended, with its own usage under its budget and the tree's ledger at it, is
// not a solo run at its own budget: its hold cannot be confirmed on a substrate that cannot hold, so it is killed.
func TestHoldTreeKillsAFirstRunWhoseChildrenEnded(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	r.rn.answer = func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		return runner.ProxyNarrowState{}, runner.ErrNarrowNotOffered
	}
	child := r.run(t, &r.root, true)
	r.spend(t, child, 1000)
	if ok, err := r.pg.UpdateRunStateIf(context.Background(), child.ID, types.RunRunning, types.RunCompleted); err != nil || !ok {
		t.Fatalf("end the child: %v %v", ok, err)
	}
	r.srv.holdTree(context.Background(), r.root.ID)
	r.wantKilledUnconfirmed(t, "a first run with only ended children", r.root)
}

// The first run's own usage from before the ledger existed counts, as a child's create counts it.
func TestHoldTreeCountsTheFirstRunsOwnUsage(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	child := r.run(t, &r.root, true)
	r.spend(t, r.root, 1000)
	if _, err := r.pg.Pool.Exec(context.Background(), `DELETE FROM run_tree_model_tokens WHERE root_run_id = $1`, r.root.ID); err != nil {
		t.Fatal(err)
	}
	r.srv.holdTree(context.Background(), child.ID)
	r.wantHeld(t, "a ledger behind the first run's own usage", child, r.root)
}

// endFirstRun ends the rig's first run and drops its proxy config, as its end does.
func (r *treeHoldRig) endFirstRun(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if ok, err := r.pg.UpdateRunStateIf(ctx, r.root.ID, types.RunRunning, types.RunCompleted); err != nil || !ok {
		t.Fatalf("end the first run: %v %v", ok, err)
	}
	if err := r.srv.dropRunProxyConfig(ctx, r.root.ID); err != nil {
		t.Fatalf("drop the first run's proxy config: %v", err)
	}
}

// A tree whose first run has ended still holds its live children once the tree's tokens are used: the budget kept on
// the ledger stands in for the dropped config. The ended first run is not pushed to, and a child whose proxy does not
// confirm is killed, as under a live first run.
func TestHoldTreeHoldsChildrenOfAnEndedFirstRun(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	ctx := context.Background()
	a, b := r.run(t, &r.root, true), r.run(t, &r.root, true)
	if err := r.pg.SetRunTreeRootMax(ctx, r.root.ID, 1000); err != nil {
		t.Fatal(err)
	}
	r.endFirstRun(t)
	if _, err := r.srv.loadRunProxyConfig(ctx, r.root.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the ended first run's config read = %v, want ErrNotFound", err)
	}
	// Below the budget nothing is pushed.
	r.spend(t, a, 999)
	r.srv.holdTree(ctx, a.ID)
	if len(r.rn.pushed) != 0 {
		t.Fatalf("pushes below the budget = %v, want none", r.rn.pushed)
	}
	r.spend(t, a, 1)
	r.srv.holdTree(ctx, a.ID)
	r.wantHeld(t, "an ended first run's children", a, b)
	if n := r.pushes(r.root.SandboxRef); n != 0 {
		t.Errorf("the ended first run was pushed %d times, want none", n)
	}

	// A child whose proxy does not confirm is killed.
	r = newTreeHoldRig(t, 1000)
	silent, held := r.run(t, &r.root, true), r.run(t, &r.root, true)
	if err := r.pg.SetRunTreeRootMax(ctx, r.root.ID, 1000); err != nil {
		t.Fatal(err)
	}
	r.endFirstRun(t)
	r.rn.answer = func(ref string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		if ref == silent.SandboxRef {
			return runner.ProxyNarrowState{Holds: true}, nil
		}
		return echoHold(ref, n)
	}
	r.spend(t, held, 1000)
	r.srv.holdTree(ctx, held.ID)
	r.wantKilledUnconfirmed(t, "a child of an ended first run with no echo", silent)
	r.wantHeld(t, "a child of an ended first run that echoes", held)
}

// An ended first run whose tree kept no budget (no row, or a row from usage alone) holds nothing, and a budget kept
// by an earlier child is replaced by the first run's current one.
func TestHoldTreeKeepsNoBudgetForAnEndedFirstRunWithNone(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	ctx := context.Background()
	child := r.run(t, &r.root, true)
	r.spend(t, child, 5000)
	r.endFirstRun(t)
	r.srv.holdTree(ctx, child.ID)
	if got := r.state(t, child.ID); got != types.RunRunning || len(r.rn.pushed) != 0 {
		t.Errorf("a tree with no kept budget: child %s, pushes %v; want RUNNING and none", got, r.rn.pushed)
	}
	if n, err := r.pg.RunTreeRootMax(ctx, r.root.ID); err != nil || n != 0 {
		t.Errorf("the budget read from a row made by usage = %d, %v; want 0", n, err)
	}
	if err := r.pg.SetRunTreeRootMax(ctx, r.root.ID, 700); err != nil {
		t.Fatal(err)
	}
	if err := r.pg.SetRunTreeRootMax(ctx, r.root.ID, 900); err != nil {
		t.Fatal(err)
	}
	if n, err := r.pg.RunTreeRootMax(ctx, r.root.ID); err != nil || n != 900 {
		t.Errorf("the budget kept twice = %d, %v; want the later, 900", n, err)
	}
	if tokens, _, err := r.pg.RunTreeLedger(ctx, r.root.ID); err != nil || tokens != 5000 {
		t.Errorf("the ledger after keeping the budget = %d, %v; want its 5000 tokens left", tokens, err)
	}
	if err := r.pg.SetRunTreeRootMax(ctx, r.root.ID, 0); err == nil {
		t.Error("keeping a budget of 0 was accepted")
	}
}

// A runner that cannot narrow a proxy kills the run for that, and not for having no sandbox.
func TestHoldTreeKillsRunOnARunnerThatCannotHold(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	child := r.run(t, &r.root, true)
	r.srv.cfg.Runner = &fakeRunner{}
	r.spend(t, child, 1000)
	r.srv.holdTree(context.Background(), child.ID)
	r.wantKilledUnconfirmed(t, "a run on a runner that cannot hold", child)
	if ev := findAudit(r.h.audit.snapshot(), child.ID, "run.budget.hold", "failure"); ev == nil || !strings.Contains(string(ev.Data), "the runner cannot hold") {
		t.Errorf("the failure row = %+v, want the reason the runner cannot hold", ev)
	}
}

// ctxAudit refuses a row written on a context that has ended, as a store write does.
type ctxAudit struct{ audit.Recorder }

func (a ctxAudit) Record(ctx context.Context, ev types.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return a.Recorder.Record(ctx, ev)
}

// A hold confirmed as the push's time runs out still writes its success row: the row is written on a context the
// push's end cannot cut. This does not prove the row survives a real store write that outlasts the kill's own bound.
func TestHoldTreeWritesItsSuccessRowAsThePushRunsOut(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	child := r.run(t, &r.root, true)
	r.srv.cfg.Audit = ctxAudit{r.srv.cfg.Audit}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The first run is pushed last, after its children: its confirm is the one that lands as the time ends.
	r.rn.answer = func(ref string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		if ref == r.root.SandboxRef {
			cancel()
		}
		return echoHold(ref, n)
	}
	r.spend(t, child, 1000)
	r.srv.holdTree(ctx, child.ID)
	if ctx.Err() == nil {
		t.Fatal("the first run was never pushed to, so the push's time never ended")
	}
	for name, run := range map[string]types.AgentRun{"a child": child, "the first run": r.root} {
		if ev := findAudit(r.h.audit.snapshot(), run.ID, "run.budget.hold", "success"); ev == nil {
			t.Errorf("%s: no run.budget.hold success row", name)
		}
		if got := r.state(t, run.ID); got != types.RunRunning {
			t.Errorf("%s: state = %s, want it still RUNNING", name, got)
		}
	}
}

// lose marks run lost (an outage), with its cut confirmed (proxy stopped) unless cutPending, and with a stop failure
// when stopFailed.
func (r *treeHoldRig) lose(t *testing.T, run types.AgentRun, cutPending, stopFailed bool) {
	t.Helper()
	if _, err := r.pg.Pool.Exec(context.Background(), `UPDATE agent_runs SET lost_at = now(), lost_reason = 'outage',
		lost_gen = lost_gen + 1, lost_cut_gen = CASE WHEN $2 THEN lost_gen + 1 ELSE NULL END,
		containment_error = CASE WHEN $3 THEN 'stop failed' ELSE '' END,
		containment_error_at = CASE WHEN $3 THEN now() ELSE NULL END WHERE id = $1`, run.ID, cutPending, stopFailed); err != nil {
		t.Fatalf("mark the run lost: %v", err)
	}
}

// A child kept lost with its proxy stopped makes no model call: the tree's hold neither pushes to it nor kills it
// when its proxy cannot answer. A lost child whose cut is still pending, or whose stop failed, may still have a
// proxy, so it is held as a live run is and killed when it cannot confirm.
func TestHoldTreeLeavesALostChildAlone(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	spender := r.run(t, &r.root, true)
	lost, pending, failed := r.run(t, &r.root, true), r.run(t, &r.root, true), r.run(t, &r.root, true)
	r.lose(t, lost, false, false)
	r.lose(t, pending, true, false)
	r.lose(t, failed, false, true)
	r.rn.answer = func(ref string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		if ref == spender.SandboxRef || ref == r.root.SandboxRef {
			return echoHold(ref, n)
		}
		return runner.ProxyNarrowState{}, runner.ErrNarrowNotSent // no proxy pod to read
	}
	r.spend(t, spender, 1000)
	r.srv.holdTree(context.Background(), spender.ID)
	if got := r.state(t, lost.ID); got != types.RunRunning || r.pushes(lost.SandboxRef) != 0 {
		t.Errorf("a lost child with its proxy stopped: state %s, %d pushes; want RUNNING and none", got, r.pushes(lost.SandboxRef))
	}
	if ev := findAudit(r.h.audit.snapshot(), lost.ID, "run.budget.hold", "failure"); ev != nil {
		t.Errorf("a lost child with its proxy stopped has a hold failure row: %+v", ev)
	}
	r.wantKilledUnconfirmed(t, "a lost child whose cut is pending", pending)
	r.wantKilledUnconfirmed(t, "a lost child whose stop failed", failed)
	for name, run := range map[string]types.AgentRun{"the first run": r.root, "the spending child": spender} {
		if r.pushes(run.SandboxRef) != 1 || r.state(t, run.ID) != types.RunRunning {
			t.Errorf("%s: %d pushes, state %s; want one and RUNNING", name, r.pushes(run.SandboxRef), r.state(t, run.ID))
		}
	}
}

// A revived run of a tree that has reached its first run's budget starts with its own budget spent, though its own
// usage is below it: its old proxy's hold is gone with that proxy. Below the tree's budget, the seed is its own usage.
func TestReviveSeedStartsHeldInASpentTree(t *testing.T) {
	for name, tc := range map[string]struct {
		siblingSpent int64
		want         int64
	}{
		"spent tree":     {1000, 600},
		"tree below max": {999, 0},
	} {
		r := newTreeHoldRig(t, 1000)
		revived, sibling := r.run(t, &r.root, true), r.run(t, &r.root, true)
		r.spend(t, sibling, tc.siblingSpent)
		cfg := &proxy.Config{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 600}}
		if rerr := r.srv.seedModelBudget(context.Background(), revived, cfg, types.ActorHuman, "sub-owner"); rerr != nil {
			t.Fatalf("%s: seed refused: %+v", name, rerr)
		}
		if cfg.ModelBudget.SpentTokens != tc.want {
			t.Errorf("%s: SpentTokens = %d, want %d", name, cfg.ModelBudget.SpentTokens, tc.want)
		}
	}
}

// A child's renewal carries its own stored tokens while its tree has budget left, and the most there can be once the
// tree has used its first run's budget, whatever the child itself spent.
func TestRenewalSpentTokensOfAChildRun(t *testing.T) {
	ctx := context.Background()
	r := newTreeHoldRig(t, 1000)
	if err := r.pg.SetRunTreeRootMax(ctx, r.root.ID, 1000); err != nil {
		t.Fatal(err)
	}
	child, sibling := r.run(t, &r.root, true), r.run(t, &r.root, true)
	r.spend(t, child, 300)
	r.spend(t, sibling, 699)
	if got, err := r.srv.renewalSpentTokens(ctx, child); err != nil || got != 300 {
		t.Errorf("below the tree's budget: %d, %v; want the child's own 300", got, err)
	}
	r.spend(t, sibling, 1)
	for name, run := range map[string]types.AgentRun{"the child": child, "the first run": r.root} {
		if got, err := r.srv.renewalSpentTokens(ctx, run); err != nil || got != math.MaxInt64 {
			t.Errorf("%s of a spent tree: %d, %v; want the most there can be", name, got, err)
		}
	}
}

// endRun marks run ended as the lease does (MarkRunEnded opens a cut), and confirms the cut when confirmed, as an end
// that succeeded does.
func (r *treeHoldRig) endRun(t *testing.T, run types.AgentRun, confirmed bool) {
	t.Helper()
	ctx := context.Background()
	if _, err := r.pg.Pool.Exec(ctx, `UPDATE agent_runs SET ends_at = now() - interval '1 minute' WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.pg.MarkRunEnded(ctx, run.ID, time.Now()); err != nil || !ok {
		t.Fatalf("MarkRunEnded = %v, %v", ok, err)
	}
	if !confirmed {
		return
	}
	cur, err := r.pg.GetRun(ctx, run.ID)
	if err != nil || cur.LostAt == nil {
		t.Fatalf("read the ended run: %+v, %v", cur, err)
	}
	gen, err := r.pg.RunLostCut(ctx, run.ID, *cur.LostAt)
	if err != nil || gen == 0 {
		t.Fatalf("the end mark opened no cut: gen %d, %v", gen, err)
	}
	if ok, err := r.pg.ConfirmRunLostCut(ctx, run.ID, gen); err != nil || !ok {
		t.Fatalf("ConfirmRunLostCut = %v, %v", ok, err)
	}
}

// pauseStopped marks run under a person's stopped pause, with its stop still owed a settle when owed.
func (r *treeHoldRig) pauseStopped(t *testing.T, run types.AgentRun, owed bool) {
	t.Helper()
	ctx := context.Background()
	if _, err := r.pg.Pool.Exec(ctx, `UPDATE agent_runs SET paused_at = now(), paused_reason = 'stopped' WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if owed {
		if _, err := r.pg.NotePauseSettle(ctx, run.ID, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
}

// failingNarrow answers a push to any run but keep as a proxy that is gone.
func failingNarrow(keep ...string) func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
	return func(ref string, n *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		if slices.Contains(keep, ref) {
			return echoHold(ref, n)
		}
		return runner.ProxyNarrowState{}, runner.ErrNarrowNotSent
	}
}

// wantLeftAlone checks run was neither pushed to nor killed.
func (r *treeHoldRig) wantLeftAlone(t *testing.T, what string, run types.AgentRun) {
	t.Helper()
	if got := r.state(t, run.ID); got != types.RunRunning || r.pushes(run.SandboxRef) != 0 {
		t.Errorf("%s: state %s, %d pushes; want RUNNING and none", what, got, r.pushes(run.SandboxRef))
	}
}

// An ended child is left alone only once its end is confirmed: the end mark opens a cut, and until a stop confirms it
// the proxy may be up. A child under a person's stopped pause is left alone once its stop has settled; while a settle
// is still owed it is held as a live run is.
func TestHoldTreeLeavesAnEndedOrStoppedChildAloneOnceConfirmed(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	spender := r.run(t, &r.root, true)
	endedDone, endedPending := r.run(t, &r.root, true), r.run(t, &r.root, true)
	stoppedDone, stoppedOwed := r.run(t, &r.root, true), r.run(t, &r.root, true)
	r.endRun(t, endedDone, true)
	r.endRun(t, endedPending, false)
	r.pauseStopped(t, stoppedDone, false)
	r.pauseStopped(t, stoppedOwed, true)
	r.rn.answer = failingNarrow(spender.SandboxRef, r.root.SandboxRef)
	r.spend(t, spender, 1000)
	r.srv.holdTree(context.Background(), spender.ID)
	r.wantLeftAlone(t, "an ended child whose end is confirmed", endedDone)
	r.wantLeftAlone(t, "a stopped child whose stop settled", stoppedDone)
	r.wantKilledUnconfirmed(t, "an ended child whose end is not confirmed", endedPending)
	r.wantKilledUnconfirmed(t, "a stopped child still owed a settle", stoppedOwed)
}

// cutUnreadPG is the store whose read of a lost run's cut fails (pass it through overPG).
type cutUnreadPG struct{ PG store.PG }

func (cutUnreadPG) RunLostCutPending(context.Context, uuid.UUID) (bool, error) {
	return false, errors.New("read failed")
}

// A lost child whose cut cannot be read may still have a proxy: it is held as a live run is, and killed when it cannot
// confirm. A first run kept lost with its cut confirmed is left alone while its live child is held.
func TestHoldTreeLostCutUnreadAndALostFirstRun(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	spender, lost := r.run(t, &r.root, true), r.run(t, &r.root, true)
	r.lose(t, lost, false, false)
	r.srv.cfg.Store = overPG(cutUnreadPG{PG: r.pg})
	r.rn.answer = failingNarrow(spender.SandboxRef, r.root.SandboxRef)
	r.spend(t, spender, 1000)
	r.srv.holdTree(context.Background(), spender.ID)
	r.wantKilledUnconfirmed(t, "a lost child whose cut could not be read", lost)

	r = newTreeHoldRig(t, 1000)
	child := r.run(t, &r.root, true)
	r.lose(t, r.root, false, false)
	r.rn.answer = failingNarrow(child.SandboxRef)
	r.spend(t, child, 1000)
	r.srv.holdTree(context.Background(), child.ID)
	r.wantLeftAlone(t, "a first run kept lost with its cut confirmed", r.root)
	if r.pushes(child.SandboxRef) != 1 || r.state(t, child.ID) != types.RunRunning {
		t.Errorf("the live child: %d pushes, state %s; want one and RUNNING", r.pushes(child.SandboxRef), r.state(t, child.ID))
	}
}

// treeUnreadPG is the store whose reads of the tree's ledger, or of the first run's own usage, fail (pass it through
// overPG).
type treeUnreadPG struct {
	PG     store.PG
	ledger bool
	root   uuid.UUID
}

func (s treeUnreadPG) RunTreeLedger(ctx context.Context, root uuid.UUID) (int64, bool, error) {
	if s.ledger {
		return 0, false, errors.New("read failed")
	}
	return s.PG.RunTreeLedger(ctx, root)
}

func (s treeUnreadPG) RunModelUsage(ctx context.Context, id uuid.UUID) (store.ModelUsageSummary, error) {
	if !s.ledger && id == s.root {
		return store.ModelUsageSummary{}, errors.New("read failed")
	}
	return s.PG.RunModelUsage(ctx, id)
}

// A revive's seed that cannot read the tree's ledger, or the first run's own usage, refuses 503: it cannot tell
// whether the new proxy must start held.
func TestReviveSeedRefusesAnUnreadTree(t *testing.T) {
	for name, ledger := range map[string]bool{"ledger": true, "first run's usage": false} {
		r := newTreeHoldRig(t, 1000)
		child := r.run(t, &r.root, true)
		r.srv.cfg.Store = overPG(treeUnreadPG{PG: r.pg, ledger: ledger, root: r.root.ID})
		cfg := &proxy.Config{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 600}}
		rerr := r.srv.seedModelBudget(context.Background(), child, cfg, types.ActorHuman, "sub-owner")
		if rerr == nil || rerr.status != http.StatusServiceUnavailable || rerr.reason != reasonReviveModelBudgetUnread {
			t.Errorf("%s unread: %+v, want 503 %s", name, rerr, reasonReviveModelBudgetUnread)
		}
	}
}
