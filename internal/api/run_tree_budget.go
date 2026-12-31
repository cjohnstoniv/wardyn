// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// treeHoldTimeout bounds one push of a tree's hold to every live run in it.
var treeHoldTimeout = 60 * time.Second

// treeHolds holds the roots whose hold push is running in this process, each with whether another was asked for
// since it began, so a burst of stored rows pushes at most once more.
var treeHolds = struct {
	sync.Mutex
	again map[uuid.UUID]bool
}{again: map[uuid.UUID]bool{}}

// beginTreeHold reports whether the caller is the one to push root's hold. While another push of it runs, that one
// is marked to be followed by one more: it may have listed the tree before the caller's change to it.
func beginTreeHold(root uuid.UUID) bool {
	treeHolds.Lock()
	defer treeHolds.Unlock()
	_, running := treeHolds.again[root]
	treeHolds.again[root] = running
	return !running
}

// endTreeHold ends the push beginTreeHold began and reports whether another was asked for while it ran.
func endTreeHold(root uuid.UUID) (again bool) {
	treeHolds.Lock()
	defer treeHolds.Unlock()
	again = treeHolds.again[root]
	delete(treeHolds.again, root)
	return again
}

// causeBudgetHoldUnconfirmed is the kill cause of a run whose proxy did not confirm its hold, or that had no sandbox
// to hold.
const causeBudgetHoldUnconfirmed = "budget_hold_unconfirmed"

// probeTreeHolds proves the root's and the parent's proxies take a budget hold, before a child starts under a
// root token budget. It answers 0 when both do; an ended root is not asked.
func (s *Server) probeTreeHolds(ctx context.Context, root, parent types.AgentRun) (status int, reason, msg string) {
	n, ok := s.cfg.Runner.(runner.ProxyNarrower)
	if !ok {
		return http.StatusConflict, reasonChildRunBudgetUnsupported, childRunBudgetUnsupportedMsg
	}
	// A first run that has ended has no proxy to ask, so the parent is asked in its place: it is live, since only a
	// live parent starts children, and it is on the same pool.
	var runs []types.AgentRun
	if parent.ID != root.ID && !isTerminalRunState(root.State) {
		runs = append(runs, root)
	}
	runs = append(runs, parent)
	for _, run := range runs {
		if run.SandboxRef == "" {
			return http.StatusServiceUnavailable, reasonChildRunBudgetUnavailable, childRunBudgetUnavailableMsg
		}
		pctx, cancel := context.WithTimeout(ctx, narrowBound(run, narrowRouteTimeout, narrowRunnerRouteTimeout))
		st, err := n.ProxyNarrowState(pctx, run.SandboxRef)
		cancel()
		switch {
		case errors.Is(err, runner.ErrNarrowNotOffered), errors.Is(err, runner.ErrNarrowUnsupported):
			return http.StatusConflict, reasonChildRunBudgetUnsupported, childRunBudgetUnsupportedMsg
		case err != nil:
			return http.StatusServiceUnavailable, reasonChildRunBudgetUnavailable, childRunBudgetUnavailableMsg
		case !st.Holds:
			return http.StatusConflict, reasonChildRunBudgetUnsupported, childRunBudgetUnsupportedMsg
		}
	}
	return 0, "", ""
}

// holdConfirmed reports whether the proxy's answer echoes the pushed hold: cause tree_budget, and a zero Until when
// the pushed one is zero (a hold for the run's life), else a zero Until or one not before the pushed one.
func holdConfirmed(st runner.ProxyNarrowState, pushed proxy.BudgetHold) bool {
	h := st.BudgetHold
	if h == nil || h.Cause != proxy.BudgetHoldTree || h.Cause != pushed.Cause {
		return false
	}
	if pushed.Until.IsZero() {
		return h.Until.IsZero()
	}
	return h.Until.IsZero() || !h.Until.Before(pushed.Until)
}

// holdTreeIfSpent pushes a tree_budget hold to every live run of runID's tree once the tree's ledger has reached
// its first run's token budget, or an uncounted answer ended it. A run whose proxy does not confirm the hold is
// killed (cause budget_hold_unconfirmed). Runs on a background goroutine; the caller has already answered.
func (s *Server) holdTreeIfSpent(runID uuid.UUID) {
	// A store that keeps no run trees has no tree to hold, so no goroutine is started for it.
	if _, ok := s.cfg.Store.(store.RunTrees); !ok {
		return
	}
	s.goBackground(func() {
		base := s.cfg.BaseCtx
		if base == nil {
			base = context.Background()
		}
		ctx, cancel := context.WithTimeout(base, treeHoldTimeout)
		defer cancel()
		s.holdTree(ctx, runID)
	})
}

// holdJoinedRunIfSpent holds a child run whose row has just committed, once its tree's budget is spent: its create
// read the tree's ledger before the commit, and a hold that listed the tree in between did not see it, so it would
// start unheld. A hold that lists the tree after the commit sees it as usual. Runs on a background goroutine.
func (s *Server) holdJoinedRunIfSpent(runID uuid.UUID) {
	if _, ok := s.cfg.Store.(store.RunTrees); !ok {
		return
	}
	s.goBackground(func() {
		base := s.cfg.BaseCtx
		if base == nil {
			base = context.Background()
		}
		ctx, cancel := context.WithTimeout(base, treeHoldTimeout)
		defer cancel()
		s.holdJoinedRun(ctx, runID)
	})
}

// holdJoinedRun is holdJoinedRunIfSpent's body: the one run is held as holdTree holds each run of its tree.
func (s *Server) holdJoinedRun(ctx context.Context, runID uuid.UUID) {
	rt, ok := s.cfg.Store.(store.RunTrees)
	if !ok {
		return
	}
	log := func(what string, err error) {
		slog.WarnContext(ctx, "wardynd: a new child run's tree hold: "+what, slog.String("run_id", runID.String()), slog.Any("err", err))
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		log("read the run", err)
		return
	}
	if run.RootRunID == nil || run.State.IsTerminal() {
		return
	}
	_, spent, err := s.treeSpent(ctx, rt, *run.RootRunID, false)
	if err != nil {
		log("read the tree's token budget", err)
		return
	}
	if !spent || s.keptWithoutProxy(ctx, run) {
		return
	}
	n, ok := s.cfg.Runner.(runner.ProxyNarrower)
	s.holdTreeTarget(ctx, n, ok, run, *run.RootRunID)
}

// treeRootMax is the token budget of a tree's first run: from its stored proxy config while it has one, else the
// budget kept on the tree's ledger when its first child started (childRunTreeBudget), since the config is dropped
// when the first run ends. It is 0 when the tree has no token budget, or a deployment that keeps no config.
func (s *Server) treeRootMax(ctx context.Context, rt store.RunTrees, rootID uuid.UUID) (int64, error) {
	cfgJSON, err := s.loadRunProxyConfig(ctx, rootID)
	switch {
	case errors.Is(err, errRunProxyConfigNotKept):
		return 0, nil
	case errors.Is(err, store.ErrNotFound):
		return rt.RunTreeRootMax(ctx, rootID)
	case err != nil:
		return 0, fmt.Errorf("read the first run's proxy config: %w", err)
	}
	var rootCfg childRunParentConfig
	if err := json.Unmarshal(cfgJSON, &rootCfg); err != nil {
		return 0, fmt.Errorf("decode the first run's proxy config: %w", err)
	}
	if rootCfg.ModelBudget == nil || rootCfg.ModelBudget.MaxTokens <= 0 {
		return 0, nil
	}
	return rootCfg.ModelBudget.MaxTokens, nil
}

// treeSpent reports whether rootID's tree has reached its first run's token budget (rootMax, 0 when the tree has
// none): its ledger, or the first run's own usage, at or past the budget, or an uncounted answer that ended it. With
// strict, a failed read of the first run's own usage is an error, as a failed ledger read is; without it (the hold's
// best effort) the ledger answers alone.
func (s *Server) treeSpent(ctx context.Context, rt store.RunTrees, rootID uuid.UUID, strict bool) (rootMax int64, spent bool, err error) {
	if rootMax, err = s.treeRootMax(ctx, rt, rootID); err != nil || rootMax <= 0 {
		return 0, false, err
	}
	tokens, exhausted, err := rt.RunTreeLedger(ctx, rootID)
	if err != nil {
		return 0, false, fmt.Errorf("read the tree's ledger: %w", err)
	}
	// The ledger starts at 0 for a first run that spent tokens before it existed, so its own usage counts too, as a
	// child's create counts it (childRunTreeBudget).
	own, ok := s.rootUsageTokens(ctx, rootID, rootMax)
	switch {
	case ok:
		tokens = max(tokens, own)
	case strict:
		return 0, false, errors.New("read the first run's model usage")
	}
	return rootMax, exhausted || tokens >= rootMax, nil
}

// keptWithoutProxy reports whether a run is kept with its proxy's stop confirmed, so it makes no model call: the
// tree's hold neither pushes to it nor kills it for not answering, and the revive or Resume that starts a new proxy
// starts it held instead (seedModelBudget). Two states qualify, each only with no containment_error:
//   - a lost or ended mark (run_lost.go, run_lease.go) whose network cut is confirmed (store.RunLostCutter);
//   - a person's stopped pause (run_pause_stop.go) whose stop has settled: no pause settle record still owed.
//
// Anything else, a pending cut or settle, a read that fails, or a store that keeps neither record, may still have a
// proxy, so it is held as a live run is.
func (s *Server) keptWithoutProxy(ctx context.Context, run types.AgentRun) bool {
	if run.ContainmentErrorAt != nil {
		return false
	}
	switch {
	case run.LostAt != nil:
		lc, ok := s.cfg.Store.(store.RunLostCutter)
		if !ok {
			return false
		}
		pending, err := lc.RunLostCutPending(ctx, run.ID)
		return err == nil && !pending
	case run.PausedReason == types.PauseStopped:
		ps, ok := s.cfg.Store.(store.PauseSettler)
		if !ok {
			return false
		}
		due, err := ps.PauseSettleFor(ctx, run.ID)
		return err == nil && due.IsZero()
	}
	return false
}

// holdTree is holdTreeIfSpent's body.
func (s *Server) holdTree(ctx context.Context, runID uuid.UUID) {
	log := func(what string, err error) {
		slog.WarnContext(ctx, "wardynd: a tree's model token hold: "+what, slog.String("run_id", runID.String()), slog.Any("err", err))
	}
	rt, ok := s.cfg.Store.(store.RunTrees)
	if !ok {
		return
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		log("read the run", err)
		return
	}
	root := run
	if run.RootRunID != nil && *run.RootRunID != run.ID {
		if root, err = s.cfg.Store.GetRun(ctx, *run.RootRunID); err != nil {
			log("read the tree's first run", err)
			return
		}
	}
	rootMax, spent, err := s.treeSpent(ctx, rt, root.ID, false)
	if err != nil {
		log("read the tree's token budget", err)
		return
	}
	if !spent { // no token budget for the tree, or one not yet reached
		if run.ID != root.ID {
			s.holdReplacedChild(ctx, rt, run)
		}
		return
	}
	if !beginTreeHold(root.ID) {
		return
	}
	defer func() {
		if endTreeHold(root.ID) {
			s.holdTreeIfSpent(root.ID) // a push of its own, with its own time
		}
	}()

	live, err := rt.RunLiveDescendants(ctx, root.ID)
	if err != nil {
		log("list the tree's runs", err)
		return
	}
	var targets []types.AgentRun
	for _, d := range live {
		if !d.State.IsTerminal() && !s.keptWithoutProxy(ctx, d) {
			targets = append(targets, d)
		}
	}
	if fresh, err := s.cfg.Store.GetRun(ctx, root.ID); err == nil {
		root = fresh
	}
	if !root.State.IsTerminal() && !s.keptWithoutProxy(ctx, root) {
		targets = append(targets, root)
	}
	if len(targets) == 0 {
		return
	}
	// A first run with no live child is held by its own proxy's count once its own usage has reached the budget, so
	// the hold goes only to a proxy that replaced another (holdReplacedProxy), and no kill follows a hold it could not
	// confirm, only when all three hold:
	//   (a) no descendant of the first run is a target (non-terminal, and not kept with its proxy stopped),
	//   (b) the first run is the only target, and
	//   (c) its own usage, from its own stored rows, has reached the first run's own stored token budget.
	// A usage read that fails is no proof of (c): the hold is pushed, and a run that cannot confirm it is killed.
	n, ok := s.cfg.Runner.(runner.ProxyNarrower)
	if len(targets) == 1 && targets[0].ID == root.ID && s.ownUsageReached(ctx, root.ID, rootMax) {
		if ok {
			s.holdReplacedProxy(ctx, n, targets[0])
		}
		return
	}
	for _, t := range targets {
		s.holdTreeTarget(ctx, n, ok, t, root.ID)
	}
}

// holdReplacedProxy holds a run at its own token budget whose proxy a revive or a live edit has replaced: an old
// proxy's answer stored after the new one's last renewal (renewalSpentTokens) is missing from its count, so that proxy
// could take more calls. It is behind by those answers alone, so a hold it does not confirm is logged and never kills
// the run; the next stored usage row asks again.
func (s *Server) holdReplacedProxy(ctx context.Context, n runner.ProxyNarrower, run types.AgentRun) {
	if gen, err := s.currentPolicyGeneration(ctx, run.ID); run.SandboxRef == "" || (err == nil && gen <= 1) {
		return // the proxy the run started with counted every answer
	}
	if err := pushTreeHold(ctx, n, run); err != nil {
		slog.WarnContext(ctx, "wardynd: a replaced proxy's model token hold was not confirmed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return
	}
	s.auditTreeHeld(ctx, run.ID, run.ID)
}

// holdReplacedChild is holdReplacedProxy for a child run, whose own token budget can end before its tree's: the
// tree's hold does not see that, so the child is held once its own stored usage reaches its own stored budget.
func (s *Server) holdReplacedChild(ctx context.Context, rt store.RunTrees, run types.AgentRun) {
	n, ok := s.cfg.Runner.(runner.ProxyNarrower)
	if !ok || run.State.IsTerminal() || s.keptWithoutProxy(ctx, run) {
		return
	}
	ownMax, err := s.treeRootMax(ctx, rt, run.ID) // run's own stored config; a child has no ledger to fall back to
	if err != nil {
		slog.WarnContext(ctx, "wardynd: read a child run's token budget", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return
	}
	if ownMax > 0 && s.ownUsageReached(ctx, run.ID, ownMax) {
		s.holdReplacedProxy(ctx, n, run)
	}
}

// pushTreeHold pushes the tree hold to one run's proxy; nil once the proxy confirmed it.
func pushTreeHold(ctx context.Context, n runner.ProxyNarrower, t types.AgentRun) error {
	pushed := proxy.BudgetHold{Cause: proxy.BudgetHoldTree}
	dctx, dcancel := context.WithTimeout(ctx, narrowBound(t, narrowDeliverTimeout, narrowRunnerDeliverTimeout))
	defer dcancel()
	st, err := n.NarrowProxy(dctx, t.SandboxRef, runner.ProxyNarrowing{BudgetHold: &pushed})
	if err == nil && !holdConfirmed(st, pushed) {
		err = errors.New("the proxy did not echo the hold")
	}
	return err
}

// auditTreeHeld records a confirmed hold, on a context the push's end cannot cut.
func (s *Server) auditTreeHeld(ctx context.Context, runID, rootID uuid.UUID) {
	ctx, cancel := holdDetached(ctx)
	defer cancel()
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.budget.hold", runID.String(), "success",
		mustJSON(map[string]any{"root_run_id": rootID.String(), "outcome": "success"})))
}

// holdTreeTarget pushes the tree hold to one run and records the confirm, or kills the run when the hold cannot be
// confirmed; ok is false when the runner cannot narrow a proxy.
func (s *Server) holdTreeTarget(ctx context.Context, n runner.ProxyNarrower, ok bool, t types.AgentRun, rootID uuid.UUID) {
	switch {
	case t.SandboxRef == "":
		// A run with no sandbox yet cannot confirm a hold, so it is not left to start unheld.
		s.holdTreeFailed(ctx, t, rootID, "no sandbox to hold")
		return
	case !ok:
		s.holdTreeFailed(ctx, t, rootID, "the runner cannot hold")
		return
	case ctx.Err() != nil:
		// The push ran out of time: a run not yet confirmed is killed, not pushed to.
		s.holdTreeFailed(ctx, t, rootID, "the hold push ran out of time")
		return
	}
	if err := pushTreeHold(ctx, n, t); err != nil {
		s.holdTreeFailed(ctx, t, rootID, err.Error())
		return
	}
	s.auditTreeHeld(ctx, t.ID, rootID)
}

// rootUsageTokens is the tokens a first run's own stored usage has spent against maxTokens, as a child's create
// counts them (spentModelTokens); ok is false when the store keeps no usage or the read fails.
func (s *Server) rootUsageTokens(ctx context.Context, runID uuid.UUID, maxTokens int64) (spent int64, ok bool) {
	us, has := s.cfg.Store.(store.ModelUsageStore)
	if !has {
		return 0, false
	}
	sum, err := us.RunModelUsage(ctx, runID)
	if err != nil {
		return 0, false
	}
	return spentModelTokens(sum, maxTokens), true
}

// ownUsageReached reports whether a run's own stored usage has reached its token budget.
func (s *Server) ownUsageReached(ctx context.Context, runID uuid.UUID, maxTokens int64) bool {
	spent, ok := s.rootUsageTokens(ctx, runID, maxTokens)
	return ok && spent >= maxTokens
}

// holdDetached is ctx's values on a context the push's end cannot cut, bounded by the kill's own budget: what a
// hold writes after the push, its audit rows and the kill, must not be lost to a push that ran out of time.
func holdDetached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
}

// holdTreeFailed records a hold that did not take, then kills the run. Both run on a context cut loose from ctx and
// bounded by the kill's own budget: ctx is the push's, and may be spent by the time a run is given up on. The kill
// follows the run through moves between live states (a start that began after the run was read), as a person's does.
func (s *Server) holdTreeFailed(ctx context.Context, run types.AgentRun, root uuid.UUID, reason string) {
	ctx, cancel := holdDetached(ctx)
	defer cancel()
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.budget.hold", run.ID.String(), "failure",
		mustJSON(map[string]any{"root_run_id": root.String(), "outcome": "failure", "reason": reason})))
	applied, _, err := s.killLiveRun(ctx, run, types.ActorSystem, "wardynd", false,
		map[string]any{"cause": causeBudgetHoldUnconfirmed, "root_run_id": root.String()})
	if err != nil {
		slog.WarnContext(ctx, "wardynd: killing a run whose tree hold was not confirmed failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return
	}
	if applied {
		return
	}
	if cur, gerr := s.cfg.Store.GetRun(ctx, run.ID); gerr == nil && !isTerminalRunState(cur.State) {
		slog.WarnContext(ctx, "wardynd: a run whose tree hold was not confirmed is still live: the kill did not apply",
			slog.String("run_id", run.ID.String()), slog.String("state", string(cur.State)))
	}
}
