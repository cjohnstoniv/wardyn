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
	kids, err := rt.RunLiveDescendants(ctx, run.ID)
	if err != nil {
		return withChildRunsStep(killData, "read the child runs")
	}
	tctx := context.WithValue(ctx, killTreeKey{}, true)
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

// killDescendant kills one descendant of parent and reports whether its kill failed. A kill that lost its race
// is not a failure. parentKC is the parent's kill confirm, nil when the parent's kill is not a person's.
func (s *Server) killDescendant(tctx context.Context, parentKC *killConfirm, parent, kid types.AgentRun) bool {
	if kid.State == types.RunKilled {
		// Already KILLED: only its sandbox is held, so its stop is confirmed again; a kill that asked for no
		// confirm has nothing to wait with.
		if parentKC == nil {
			return true
		}
		s.startKillConfirm(kid, time.Now(), false)
		parentKC.confirming.Store(true)
		return false
	}
	kctx := tctx
	if parentKC != nil {
		kctx = withKillConfirm(tctx, false)
	}
	applied, data, err := s.killRunCascade(kctx, kid, types.ActorSystem, "wardynd",
		map[string]any{"cause": "parent_killed", "parent_run_id": parent.ID})
	if err != nil || len(data) > 0 {
		return true
	}
	if !applied {
		return false
	}
	if kc, ok := kctx.Value(killConfirmKey{}).(*killConfirm); ok && kc.confirming.Load() {
		parentKC.confirming.Store(true)
		s.startKillConfirm(kid, kc.start, false)
	}
	return false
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

// sweepOrphanChildRuns ends each child run that is still live after its parent ended any other way than a kill.
func (s *Server) sweepOrphanChildRuns(ctx context.Context) error {
	rt, ok := s.cfg.Store.(store.RunTrees)
	if !ok {
		return nil
	}
	runs, err := rt.OrphanChildRuns(ctx, orphanChildRunBatch)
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
		if isTerminalRunState(a.State) {
			return reviveRefused(http.StatusConflict, reasonReviveParentEnded, "the run's parent run has ended; a child run is not revived after it")
		}
	}
	return nil
}
