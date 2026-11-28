// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// reviveRowStore answers GetRun with the row the test says the run has now, after the revive read it.
type reviveRowStore struct {
	*lostStore
	row    types.AgentRun
	rowErr error
}

func (s *reviveRowStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return s.row, s.rowErr
}

// countingStarter counts the agent starts a revive makes.
type countingStarter struct{ starts atomic.Int32 }

func (c *countingStarter) StartSandbox(context.Context, string) error {
	c.starts.Add(1)
	return nil
}

// TestReviveStartAgent_ReReadsTheDeadlineBeforeTheStart: reviveStartAgent is the code after a claim that was
// allowed. It reads the run's deadline as it stands then, not as the revive first read it, so a cap or an end
// that passed during the proxy's replacement keeps the agent stopped.
func TestReviveStartAgent_ReReadsTheDeadlineBeforeTheStart(t *testing.T) {
	for _, c := range []struct {
		name     string
		change   func(r *types.AgentRun)
		rowErr   error
		wantRun  bool
		wantWhy  string
		wantFail bool
	}{
		{name: "end_shortened_during_proxy_work", change: func(r *types.AgentRun) {
			end := r.EndsAt.Add(-2 * time.Hour)
			r.EndsAt = &end
		}, wantWhy: reasonReviveMaxAge, wantFail: true},
		{name: "cap_passed_during_proxy_work", change: func(r *types.AgentRun) {
			capAt := r.LifetimeCapAt.Add(-3 * time.Hour)
			r.LifetimeCapAt = &capAt
		}, wantWhy: reasonReviveMaxAge, wantFail: true},
		{name: "row_unreadable", rowErr: errors.New("read failed"), wantWhy: reasonReviveAgentStartFailedLost, wantFail: true},
		{name: "still_live", wantRun: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLostFixture(t)
			now := f.now // the fixture's clock, T, which is also the database's
			end, capAt := now.Add(time.Hour), now.Add(2*time.Hour)
			// The run as the revive read it: lost (reboot), with its end and cap still ahead.
			snapshot := f.st.run
			snapshot.EndsAt, snapshot.LifetimeCapAt = &end, &capAt
			snapshot.LostAt, snapshot.LostReason = &now, types.LostReboot
			row := snapshot
			if c.change != nil {
				c.change(&row)
			}
			f.srv.cfg.Store = &reviveRowStore{lostStore: f.ls, row: row, rowErr: c.rowErr}
			starter := &countingStarter{}

			rerr := f.srv.reviveStartAgent(context.Background(), context.Background(), starter, snapshot, 0, time.Time{}, map[string]any{}, types.ActorSystem, "test")

			if c.wantRun {
				if rerr != nil || starter.starts.Load() != 1 {
					t.Fatalf("a run still inside its deadline: error %v, starts %d; want nil and 1", rerr, starter.starts.Load())
				}
				return
			}
			if n := starter.starts.Load(); n != 0 {
				t.Errorf("the agent was started %d times past the run's deadline, want 0", n)
			}
			if rerr == nil || !rerr.lost || rerr.reason != c.wantWhy {
				t.Fatalf("reviveStartAgent = %+v, want a lost refusal with reason %q", rerr, c.wantWhy)
			}
			fails := f.audit.eventsFor(snapshot.ID, "run.revive")
			if len(fails) != 1 || fails[0].Outcome != "failure" || leaseAuditData(t, fails[0])["error"] != auditStepReviveStart {
				t.Errorf("run.revive events = %+v, want one failure at step %q", fails, auditStepReviveStart)
			}
		})
	}
}
