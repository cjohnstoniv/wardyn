// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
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
}

var _ runner.ProxyNarrower = (*holdRunner)(nil)

func (r *holdRunner) ProxyNarrowState(_ context.Context, ref string) (runner.ProxyNarrowState, error) {
	return r.answer(ref, nil)
}

func (r *holdRunner) NarrowProxy(_ context.Context, ref string, n runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
	r.mu.Lock()
	if r.pushed == nil {
		r.pushed = map[string][]runner.ProxyNarrowing{}
	}
	r.pushed[ref] = append(r.pushed[ref], n)
	r.mu.Unlock()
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
	t0 := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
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
	}
	// A proxy that does not take a hold refuses the child, and leaves the ceiling as it was.
	s.cfg.Runner = &holdRunner{fakeRunner: &fakeRunner{}, answer: func(string, *runner.ProxyNarrowing) (runner.ProxyNarrowState, error) {
		return runner.ProxyNarrowState{}, nil
	}}
	cc := &childRunCreate{parent: parent}
	wantChildRefusal(t, "no holds", s.childRunTreeBudget(context.Background(), fake, cc, pc), http.StatusConflict, reasonChildRunBudgetUnsupported)
	if cc.ceiling.Limits.MaxRunModelTokens != 0 {
		t.Errorf("a refused child's ceiling = %d, want it untouched", cc.ceiling.Limits.MaxRunModelTokens)
	}
}

// treeHoldRig is a tree of runs on a real Postgres under a first run with a token budget.
type treeHoldRig struct {
	h    *harness
	srv  *Server
	pg   store.PG
	rn   *holdRunner
	root types.AgentRun
}

func newTreeHoldRig(t *testing.T, rootBudget int64) *treeHoldRig {
	t.Helper()
	h := newHarness(t)
	pg := store.NewPG(throwawayPGPool(t))
	cfg := baseTestConfig(h, pg)
	cfg.RunConfigKey = make([]byte, 32)
	rn := &holdRunner{fakeRunner: &fakeRunner{}, answer: echoHold}
	cfg.Runner = rn
	srv := New(cfg)
	r := &treeHoldRig{h: h, srv: srv, pg: pg, rn: rn}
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
		ConfinementClass: types.CC2, CreatedAt: now, UpdatedAt: now}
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
	if ev := findAudit(r.h.audit.snapshot(), b.ID, "run.budget_hold", "success"); ev == nil {
		t.Error("no run.budget_hold success row for a held child")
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
	if ev := findAudit(r.h.audit.snapshot(), silent.ID, "run.budget_hold", "failure"); ev == nil {
		t.Error("no run.budget_hold failure row for the run that did not confirm")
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
	if ev := findAudit(r.h.audit.snapshot(), pending.ID, "run.budget_hold", "failure"); ev == nil || !strings.Contains(string(ev.Data), "no sandbox to hold") {
		t.Errorf("the pending child's failure row = %+v, want the reason no sandbox to hold", ev)
	}
	if n := len(r.rn.pushed); n != 2 || r.pushes(started.SandboxRef) != 1 || r.pushes(r.root.SandboxRef) != 1 {
		t.Errorf("pushes = %v, want one each for the root and the started child and none for the pending one", r.rn.pushed)
	}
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

// A spooled usage row that crosses the budget when a runner replays it holds the tree like a direct one.
func TestHoldTreeAfterSpoolReplay(t *testing.T) {
	r := newTreeHoldRig(t, 1000)
	child := r.run(t, &r.root, true)
	r.spend(t, child, 1000)
	r.srv.holdTreeIfSpent(child.ID)
	r.srv.WaitBackground()
	if r.pushes(child.SandboxRef) != 1 || r.pushes(r.root.SandboxRef) != 1 {
		t.Errorf("after a replayed row the pushes were %d and %d, want one each", r.pushes(child.SandboxRef), r.pushes(r.root.SandboxRef))
	}
}
