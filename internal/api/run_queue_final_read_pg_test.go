// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A promoted run whose final state read fails before dispatch, on a real Postgres. Guarded by WARDYN_TEST_PG.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// queueFinalReadFault fails once the read a queued start makes on its daemon context after it wrote the
// run's start columns: the one that decides whether a kill won before the run is dispatched. A read on the
// start's own context, which carries the promoted-start mark, is left alone.
type queueFinalReadFault struct {
	PG    store.PG
	fired atomic.Bool
}

func (s *queueFinalReadFault) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	out, err := s.PG.GetRun(ctx, id)
	if err == nil && out.State == types.RunPending && out.SPIFFEID != "" && ctx.Value(promotedStartCtxKey{}) == nil && s.fired.CompareAndSwap(false, true) {
		return types.AgentRun{}, errors.New("the database went away")
	}
	return out, err
}

// A read error at the final check is not a kill: the run fails through the start's failure path and frees
// its slot, is never dispatched, and does not stay PENDING.
func TestPG_QueuedStartFailsTheRunWhenItsFinalReadFails(t *testing.T) {
	e := newQueueEnv(t)
	pool := e.cappedPool("Busy", 1)
	occupant := e.occupy(pool)
	waiting := e.queuedLaunch(e.person, pool, "")
	fault := &queueFinalReadFault{PG: e.pg}
	prev := e.srv.cfg.Store
	e.srv.cfg.Store = overPG(fault)
	defer func() { e.srv.cfg.Store = prev }()

	e.free(occupant)
	got := e.waitFailed(waiting.ID)
	if !fault.fired.Load() {
		t.Fatal("the final read was never reached")
	}
	if got.FailureHint != queueStartFailedHint {
		t.Errorf("failure hint %q, want the start's failure sentence", got.FailureHint)
	}
	e.runner.fakeRunner.mu.Lock()
	dispatched := e.runner.fakeRunner.lastSpec.RunID == waiting.ID
	e.runner.fakeRunner.mu.Unlock()
	if dispatched {
		t.Error("a run whose final read failed was dispatched")
	}
}
