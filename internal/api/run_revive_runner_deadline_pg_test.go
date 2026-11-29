// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// reviveSlotHold is how long the subtests that let a deadline pass hold the owner's lease slot. It must stay
// below leaseWait, or the start gives up on the slot instead of waiting it out; the deadline those subtests set
// is 2 seconds ahead, so it passes during the hold.
const reviveSlotHold = 3500 * time.Millisecond

func (f *runnerLeaseFixture) leaseFramesOf(run uuid.UUID) int {
	f.leaseMu.Lock()
	defer f.leaseMu.Unlock()
	n := 0
	for _, l := range f.leaseFrames {
		if l.RunID == run {
			n++
		}
	}
	return n
}

func (f *runnerLeaseFixture) startCalls(run uuid.UUID) int {
	n := 0
	for _, c := range f.fake.Calls {
		if c == "start fake-"+run.String() {
			n++
		}
	}
	return n
}

// TestPG_RunnerLease_ReviveStartReReadsTheEndAfterTheSlotWait: the revive's Start on a runner is sent on the
// run's deadline as it stands after the owner's lease slot and the run's lock were waited for, and the lease
// carries the earlier of the run's end and its lifetime cap.
func TestPG_RunnerLease_ReviveStartReReadsTheEndAfterTheSlotWait(t *testing.T) {
	for _, c := range []struct {
		name     string
		set      string // the deadline edit, made after the claim
		hold     bool   // hold the owner's lease slot until the deadline has passed
		wantEnd  string // the row column the lease must carry, "" for none
		wantFail bool
	}{
		{"end_passes_during_the_slot_wait", "ends_at = now() + interval '2 seconds'", true, "", true},
		{"current_end_in_the_lease", "ends_at = now() + interval '30 minutes'", false, "ends_at", false},
		{"cap_without_end_in_the_lease", "ends_at = NULL, lifetime_cap_at = now() + interval '30 minutes'", false, "lifetime_cap_at", false},
		{"cap_passes_during_the_slot_wait", "ends_at = NULL, lifetime_cap_at = now() + interval '2 seconds'", true, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRunnerLeaseFixture(t)
			run := f.localRun(t, 0)
			f.running(t, &run, nil)
			f.placed(t, &run)
			if _, err := f.st.Pool.Exec(f.ctx, "UPDATE agent_runs SET ends_at = now() + interval '1 hour', lifetime_cap_at = now() + interval '2 hours' WHERE id = $1", run.ID); err != nil {
				t.Fatal(err)
			}
			if lost, err := f.st.MarkRunLost(f.ctx, run.ID, types.LostReboot, time.Now(), 0); err != nil || !lost {
				t.Fatalf("mark lost = %v, %v", lost, err)
			}
			// The run as the revive first read it: lost, its end an hour ahead.
			snapshot, err := f.st.GetRun(f.ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The claim a revive that starts the agent makes; without it the runner refuses the Start of a lost run.
			owedAt, claimed, err := f.st.MarkRunRevivedOwingStart(f.ctx, run.ID, types.LostReboot, nil, 0, store.PolicySlot{})
			if err != nil || !claimed {
				t.Fatalf("claim = %v, %v", claimed, err)
			}
			if cur, err := f.st.GetRun(f.ctx, run.ID); err != nil || cur.LostAt != nil {
				t.Fatalf("after the claim: lost_at %v, err %v; want it cleared", cur.LostAt, err)
			}
			if _, err := f.st.Pool.Exec(f.ctx, "UPDATE agent_runs SET "+c.set+" WHERE id = $1", run.ID); err != nil {
				t.Fatal(err)
			}
			starter, ok := f.srv.cfg.Runner.(runner.SandboxStarter)
			if !ok {
				t.Fatal("the runner cannot start a sandbox")
			}
			startsBefore, framesBefore := f.startCalls(run.ID), f.leaseFramesOf(run.ID)

			revive := func() *reviveError {
				return f.srv.reviveStartAgent(f.ctx, f.ctx, starter, snapshot, 0, owedAt, map[string]any{}, types.ActorSystem, "test")
			}
			var rerr *reviveError
			if c.hold {
				release, ok := f.srv.runnerOwnerSlots(run.CreatedBy).acquireLease(f.ctx, 0)
				if !ok {
					t.Fatal("the runner's slot is taken")
				}
				done := make(chan *reviveError, 1)
				go func() { done <- revive() }()
				time.Sleep(reviveSlotHold)
				release()
				rerr = <-done
			} else {
				rerr = revive()
			}

			if c.wantFail {
				if rerr == nil || !rerr.lost || rerr.reason != reasonReviveMaxAge {
					t.Fatalf("reviveStartAgent = %+v, want a lost refusal with reason %q", rerr, reasonReviveMaxAge)
				}
				if n := f.startCalls(run.ID) - startsBefore; n != 0 {
					t.Errorf("the runner was told to start the agent %d times past the run's deadline, want 0", n)
				}
				if n := f.leaseFramesOf(run.ID) - framesBefore; n != 0 {
					t.Errorf("%d lease frames were sent after the claim, want none", n)
				}
				return
			}
			if rerr != nil {
				t.Fatalf("reviveStartAgent = %+v, want nil", rerr)
			}
			if n := f.startCalls(run.ID) - startsBefore; n != 1 {
				t.Fatalf("start calls = %d, want 1: %v", n, f.fake.Calls)
			}
			row, err := f.st.GetRun(f.ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := row.EndsAt
			if c.wantEnd == "lifetime_cap_at" {
				want = row.LifetimeCapAt
			}
			if want == nil {
				t.Fatalf("the row has no %s", c.wantEnd)
			}
			if got := f.leaseEnd(run.ID, *want); !got.Equal(*want) {
				t.Errorf("the runner holds a lease ending %v, want the row's %s %v", got, c.wantEnd, *want)
			}
		})
	}
}
