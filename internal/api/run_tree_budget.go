// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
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

// treeHolds holds the roots whose hold push is running in this process, so a burst of stored rows pushes once.
var treeHolds sync.Map

// causeBudgetHoldUnconfirmed is the kill cause of a run whose proxy did not confirm its hold, or that had no sandbox
// to hold.
const causeBudgetHoldUnconfirmed = "budget_hold_unconfirmed"

// probeTreeHolds proves the root's and the parent's proxies take a budget hold, before a child starts under a
// root token budget. It answers 0 when both do.
func (s *Server) probeTreeHolds(ctx context.Context, root, parent types.AgentRun) (status int, reason, msg string) {
	n, ok := s.cfg.Runner.(runner.ProxyNarrower)
	if !ok {
		return http.StatusConflict, reasonChildRunBudgetUnsupported, childRunBudgetUnsupportedMsg
	}
	runs := []types.AgentRun{root}
	if parent.ID != root.ID {
		runs = append(runs, parent)
	}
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
	cfgJSON, err := s.loadRunProxyConfig(ctx, root.ID)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, errRunProxyConfigNotKept) {
		return // no stored config, so no token budget to hold
	}
	if err != nil {
		log("read the first run's proxy config", err)
		return
	}
	var rootCfg childRunParentConfig
	if err := json.Unmarshal(cfgJSON, &rootCfg); err != nil {
		log("decode the first run's proxy config", err)
		return
	}
	if rootCfg.ModelBudget == nil || rootCfg.ModelBudget.MaxTokens <= 0 {
		return
	}
	rootMax := rootCfg.ModelBudget.MaxTokens
	tokens, exhausted, err := rt.RunTreeLedger(ctx, root.ID)
	if err != nil {
		log("read the tree's ledger", err)
		return
	}
	if !exhausted && tokens < rootMax {
		return
	}
	if _, running := treeHolds.LoadOrStore(root.ID, struct{}{}); running {
		return
	}
	defer treeHolds.Delete(root.ID)

	live, err := rt.RunLiveDescendants(ctx, root.ID)
	if err != nil {
		log("list the tree's runs", err)
		return
	}
	var targets []types.AgentRun
	for _, d := range live {
		if !d.State.IsTerminal() {
			targets = append(targets, d)
		}
	}
	if fresh, err := s.cfg.Store.GetRun(ctx, root.ID); err == nil {
		root = fresh
	}
	if !root.State.IsTerminal() {
		targets = append(targets, root)
	}
	if len(targets) == 0 {
		return
	}
	// A first run with no live child is held by its own proxy's count once its own usage has reached the budget:
	// a hold it cannot confirm there is no tree's hold, so it is not killed for it.
	if len(targets) == 1 && targets[0].ID == root.ID && s.ownUsageReached(ctx, root.ID, rootMax) {
		return
	}
	n, ok := s.cfg.Runner.(runner.ProxyNarrower)
	for _, t := range targets {
		if t.SandboxRef == "" || !ok {
			// A run with no sandbox yet cannot confirm a hold, so it is not left to start unheld.
			s.holdTreeFailed(ctx, t, root.ID, "no sandbox to hold")
			continue
		}
		pushed := proxy.BudgetHold{Cause: proxy.BudgetHoldTree}
		dctx, dcancel := context.WithTimeout(ctx, narrowBound(t, narrowDeliverTimeout, narrowRunnerDeliverTimeout))
		st, err := n.NarrowProxy(dctx, t.SandboxRef, runner.ProxyNarrowing{BudgetHold: &pushed})
		dcancel()
		switch {
		case err != nil:
			s.holdTreeFailed(ctx, t, root.ID, err.Error())
		case !holdConfirmed(st, pushed):
			s.holdTreeFailed(ctx, t, root.ID, "the proxy did not echo the hold")
		default:
			s.recordAudit(ctx, s.auditEvent(&t.ID, types.ActorSystem, "wardynd", "run.budget_hold", t.ID.String(), "success",
				mustJSON(map[string]any{"root_run_id": root.ID.String(), "outcome": "success"})))
		}
	}
}

// ownUsageReached reports whether a run's own stored usage has reached its token budget.
func (s *Server) ownUsageReached(ctx context.Context, runID uuid.UUID, maxTokens int64) bool {
	us, ok := s.cfg.Store.(store.ModelUsageStore)
	if !ok {
		return false
	}
	sum, err := us.RunModelUsage(ctx, runID)
	return err == nil && spentModelTokens(sum, maxTokens) >= maxTokens
}

// holdTreeFailed records a hold that did not take, then kills the run.
func (s *Server) holdTreeFailed(ctx context.Context, run types.AgentRun, root uuid.UUID, reason string) {
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.budget_hold", run.ID.String(), "failure",
		mustJSON(map[string]any{"root_run_id": root.String(), "outcome": "failure", "reason": reason})))
	if _, _, err := s.killRunCascade(ctx, run, types.ActorSystem, "wardynd",
		map[string]any{"cause": causeBudgetHoldUnconfirmed, "root_run_id": root.String()}); err != nil {
		slog.WarnContext(ctx, "wardynd: killing a run whose tree hold was not confirmed failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
	}
}
