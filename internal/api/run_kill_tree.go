// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// orphanChildRunBatch is how many orphaned child runs one watcher tick ends.
const orphanChildRunBatch = 100

// killTreeKey marks a kill that a parent's cascade started, so that kill does not walk its own descendants again.
type killTreeKey struct{}

// killDescendants kills run's live descendants, deepest first, once run's own kill claim has won: each through
// killRunCascade with the system as killer and cause parent_killed. A person's kill (withKillConfirm) gives each
// descendant its own confirm, and a descendant still confirming marks run's kill as confirming, so its 202 says
// teardown: confirming and the run's confirm waits for the descendants (confirmDescendantsGone). A descendant
// whose kill failed, or a descendants read that failed, adds a child_runs step to killData.
func (s *Server) killDescendants(ctx context.Context, run types.AgentRun, killData map[string]any) map[string]any {
	if ctx.Value(killTreeKey{}) != nil {
		return killData
	}
	rt, ok := s.cfg.Store.(store.RunTrees)
	if !ok {
		return killData
	}
	// The run's own tail has spent part of ctx's deadline; the read and the descendants' re-reads get a bound of their own.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
	defer cancel()
	kids, err := rt.RunLiveDescendants(rctx, run.ID)
	if err != nil {
		return withChildRunsStep(killData, "read the child runs")
	}
	tctx := context.WithValue(rctx, killTreeKey{}, true) // the descendants' re-reads share the read's own bound too
	parentKC, _ := ctx.Value(killConfirmKey{}).(*killConfirm)
	var failed []string
	for _, kid := range kids {
		if s.killDescendant(tctx, parentKC, run, kid) {
			failed = append(failed, kid.ID.String())
		}
	}
	if len(failed) > 0 {
		return withChildRunsStep(killData, strings.Join(failed, ","))
	}
	return killData
}

// withChildRunsStep adds the child_runs failed step to killData, making the map when it is nil.
func withChildRunsStep(killData map[string]any, step string) map[string]any {
	if killData == nil {
		killData = map[string]any{}
	}
	killData["child_runs"] = step
	return killData
}

// killDescendant kills one descendant of parent and reports whether its kill failed. A descendant that moved
// between live states under the kill is read again and claimed from where it is (killLiveRun); one that ended
// or that another kill took is not a failure. parentKC is the parent's kill confirm, nil when the parent's kill
// is not a person's.
func (s *Server) killDescendant(tctx context.Context, parentKC *killConfirm, parent, kid types.AgentRun) bool {
	if kid.State == types.RunKilled {
		return s.confirmKilledDescendant(parentKC, kid)
	}
	kctx := tctx
	if parentKC != nil {
		kctx = withKillConfirm(tctx, false)
	}
	applied, data, err := s.killLiveRun(kctx, kid, types.ActorSystem, "wardynd", false,
		map[string]any{"cause": "parent_killed", "parent_run_id": parent.ID})
	if err != nil || len(data) > 0 {
		return true
	}
	if !applied {
		return s.unappliedDescendantFailed(tctx, parentKC, kid)
	}
	kc, ok := kctx.Value(killConfirmKey{}).(*killConfirm)
	if ok && kc.queued.Load() {
		parentKC.queued.Store(true) // the parent's 202 does not time its kill; its answer does not change
	}
	if ok && kc.confirming.Load() {
		parentKC.confirming.Store(true)
		s.startKillConfirm(kid, kc.start, false)
	}
	return false
}

// confirmKilledDescendant is the already KILLED descendant: only its sandbox is held, so its stop is confirmed
// again; a kill that asked for no confirm has nothing to wait with, and that is a failed step.
func (s *Server) confirmKilledDescendant(parentKC *killConfirm, kid types.AgentRun) bool {
	if parentKC == nil {
		return true
	}
	s.startKillConfirm(kid, time.Now(), false)
	parentKC.confirming.Store(true)
	return false
}

// unappliedDescendantFailed decides a descendant whose kill claimed nothing: one that ended, or that another kill
// took (KILLED, its stop then confirmed as a person's kill waits for it), is not a failure; one still live after the
// retries, or that cannot be read, is.
func (s *Server) unappliedDescendantFailed(ctx context.Context, parentKC *killConfirm, kid types.AgentRun) bool {
	cur, err := s.cfg.Store.GetRun(ctx, kid.ID)
	switch {
	case err != nil:
		return !errors.Is(err, store.ErrNotFound)
	case cur.State == types.RunKilled:
		// The kill that took it owns its teardown; a person's kill waits for that stop, any other has no confirm to wait with.
		if parentKC != nil && cur.SandboxRef != "" {
			s.confirmKilledDescendant(parentKC, cur)
		}
		return false
	}
	return !isTerminalRunState(cur.State)
}

// confirmDescendantsGone is nil once run has no live descendant. A descendant still live, or a read that
// failed, makes the run's confirm try again until they are gone or its window ends.
func (s *Server) confirmDescendantsGone(ctx context.Context, run types.AgentRun) error {
	rt, ok := s.cfg.Store.(store.RunTrees)
	if !ok {
		return nil
	}
	kids, err := rt.RunLiveDescendants(ctx, run.ID)
	if err != nil {
		return fmt.Errorf("%w: read the child runs: %w", errKillConfirmBusy, err)
	}
	if len(kids) > 0 {
		return fmt.Errorf("%w: %d child runs not yet stopped", runner.ErrTeardownConfirming, len(kids))
	}
	return nil
}

// sweepOrphanChildRuns ends each child run that is still live after its parent ended any other way than a kill. A
// store that pages them is read one page a pass from where the last pass stopped, so a page of runs whose end keeps
// failing does not hold newer orphans live; a pass whose ctx ended keeps its position.
func (s *Server) sweepOrphanChildRuns(ctx context.Context) error {
	rt, ok := s.cfg.Store.(store.RunTrees)
	if !ok {
		return nil
	}
	var runs []types.AgentRun
	var err error
	if pager, paged := s.cfg.Store.(store.OrphanChildRunPager); paged {
		var next *store.SweepCursor
		runs, next, err = pager.OrphanChildRunsAfter(ctx, s.orphanSweepAfter.Load(), orphanChildRunBatch)
		if err == nil {
			defer func() {
				if ctx.Err() == nil {
					s.orphanSweepAfter.Store(next)
				}
			}()
		}
	} else {
		runs, err = rt.OrphanChildRuns(ctx, orphanChildRunBatch)
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, run := range runs {
		if run.ParentRunID == nil {
			continue
		}
		_, _, err := s.killRunCascade(ctx, run, types.ActorSystem, "wardynd",
			map[string]any{"cause": "parent_ended", "parent_run_id": *run.ParentRunID})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// runPastItsEnd is a run that is in a terminal state, or that is still RUNNING after reaching its own end (held for its
// files): neither takes a child run's work any more.
func runPastItsEnd(run types.AgentRun) bool {
	return isTerminalRunState(run.State) || (run.LostAt != nil && run.LostReason == types.LostEnded)
}

// reviveUnderEndedAncestor refuses the revive of a child run whose parent, or a run above it, has ended.
func (s *Server) reviveUnderEndedAncestor(ctx context.Context, run types.AgentRun) *reviveError {
	if run.ParentRunID == nil {
		return nil
	}
	rt, ok := s.cfg.Store.(store.RunTrees)
	if !ok {
		return nil
	}
	ancestors, err := rt.RunAncestors(ctx, run.ID)
	if err != nil {
		return reviveRefused(http.StatusInternalServerError, reasonInternalError, "could not read the run's parent runs")
	}
	for _, a := range ancestors {
		if runPastItsEnd(a) {
			return reviveRefused(http.StatusConflict, reasonReviveParentEnded, "the run's parent run has ended; a child run is not revived after it")
		}
	}
	return nil
}
