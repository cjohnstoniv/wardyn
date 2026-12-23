// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// queueWriteStore serves the queue sweep one row of each kind and fails the one write that failing names.
type queueWriteStore struct {
	queueListStore
	run     types.AgentRun
	failing string
}

func (q queueWriteStore) write(name string) error {
	if q.failing == name {
		return errors.New("write " + name + " failed")
	}
	return nil
}

func (q queueWriteStore) ExpiredQueueEntries(context.Context, time.Time, int) ([]store.RunQueueEntry, error) {
	return []store.RunQueueEntry{{RunID: q.run.ID}}, nil
}

func (q queueWriteStore) ExitQueuedRun(context.Context, uuid.UUID, types.RunState, string, string) (bool, error) {
	return q.failing == "", q.write("end")
}

func (q queueWriteStore) StalePromotedRuns(context.Context, time.Duration) ([]types.AgentRun, error) {
	return []types.AgentRun{q.run}, nil
}

func (q queueWriteStore) FailStalePromotedRun(context.Context, uuid.UUID, time.Duration) (bool, error) {
	return false, q.write("fail")
}

func (q queueWriteStore) UpdateRunStateIf(context.Context, uuid.UUID, types.RunState, types.RunState) (bool, error) {
	return false, q.write("fail")
}

// GetRun is the re-read after a transition that did not apply: still PENDING when the write itself
// failed, otherwise already ended by someone else, which is no failure.
func (q queueWriteStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	run := q.run
	if q.failing != "fail" {
		run.State = types.RunKilled
	}
	return run, nil
}

func (q queueWriteStore) QueuePoolIDs(context.Context) ([]uuid.UUID, error) {
	return []uuid.UUID{uuid.New()}, nil
}

func (q queueWriteStore) PromoteRunQueue(context.Context, store.PromotePass, store.QueueAdmit) ([]store.PromotedRun, []store.QueueHeld, error) {
	return nil, nil, q.write("promote")
}

// A waiting run the sweep cannot end, a stale promoted run it cannot fail and a pool it cannot promote
// are each returned, so the sweeper's health shows them; a sweep whose writes all work returns nil.
func TestSweepRunQueueReturnsAFailedWrite(t *testing.T) {
	for _, tc := range []struct{ failing, want string }{
		{"", ""},
		{"end", "write end failed"},
		{"fail", "write fail failed"},
		{"promote", "write promote failed"},
	} {
		t.Run("failing "+tc.failing, func(t *testing.T) {
			h := newHarness(t)
			h.srv.cfg.Store = queueWriteStore{run: types.AgentRun{ID: uuid.New(), State: types.RunPending}, failing: tc.failing}
			err := h.srv.SweepRunQueue(context.Background())
			if tc.failing == "" {
				if err != nil {
					t.Fatalf("SweepRunQueue = %v, want nil when every write works", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("SweepRunQueue = %v, want an error carrying %q", err, tc.want)
			}
		})
	}
}

// revokedEndStore lists one waiting run of a revoked runner and cannot read it back to end it.
type revokedEndStore struct {
	queueListStore
	runID uuid.UUID
}

func (q revokedEndStore) QueueEntriesOfRevokedRunners(context.Context, int) ([]store.RunQueueEntry, error) {
	return []store.RunQueueEntry{{RunID: q.runID}}, nil
}

func (q revokedEndStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{}, errors.New("read the run failed")
}

// A waiting run of a revoked runner that the sweep cannot end is returned, naming the run, so the
// sweeper's health shows it instead of a tick that looks clean.
func TestSweepRunQueueReturnsAFailedEndOfARevokedRunnersRun(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	h.srv.cfg.Store = revokedEndStore{runID: runID}
	err := h.srv.SweepRunQueue(context.Background())
	if err == nil || !strings.Contains(err.Error(), "end run "+runID.String()+", waiting for a revoked runner") {
		t.Fatalf("SweepRunQueue = %v, want an error naming run %s", err, runID)
	}
}

// bookedQueueStore keeps waiting runs in memory and serves the sweep's two pages of them as the database does.
type bookedQueueStore struct {
	queueListStore
	rows *[]store.RunQueueEntry
	ends map[uuid.UUID]string
}

func (q bookedQueueStore) page(limit int, at func(store.RunQueueEntry) time.Time, now time.Time) ([]store.RunQueueEntry, error) {
	var out []store.RunQueueEntry
	for _, e := range *q.rows {
		if _, ended := q.ends[e.RunID]; !ended && !at(e).After(now) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b store.RunQueueEntry) int { return at(a).Compare(at(b)) })
	return out[:min(limit, len(out))], nil
}

func (q bookedQueueStore) DueScheduledQueueEntries(_ context.Context, now time.Time, limit int) ([]store.RunQueueEntry, error) {
	return q.page(limit, func(e store.RunQueueEntry) time.Time { return *e.StartAt }, now)
}

func (q bookedQueueStore) ExpiredQueueEntries(_ context.Context, now time.Time, limit int) ([]store.RunQueueEntry, error) {
	return q.page(limit, func(e store.RunQueueEntry) time.Time { return e.DeadlineAt }, now)
}

func (q bookedQueueStore) ExitQueuedRun(_ context.Context, id uuid.UUID, _ types.RunState, detail, _ string) (bool, error) {
	q.ends[id] = detail
	return true, nil
}

func (q bookedQueueStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{ID: id, State: types.RunQueued}, nil
}

// After a long stop with scheduled runs off, one tick's page of booked runs may not reach a run whose deadline has
// passed too: the expiry ends it for the switch all the same, not for its wait.
func TestSweepRunQueueEndsABookedRunPastThePageForTheSwitch(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("scheduled runs on=%v", on), func(t *testing.T) {
			t.Setenv(envScheduledRuns, map[bool]string{true: "1"}[on])
			h := newHarness(t)
			now := h.srv.cfg.Now().UTC()
			var rows []store.RunQueueEntry
			for i := range 201 {
				start := now.Add(time.Duration(i-300) * time.Second)
				rows = append(rows, store.RunQueueEntry{RunID: uuid.New(), PoolID: uuid.New(), QueuedAt: now.Add(-time.Hour), StartAt: &start, DeadlineAt: now.Add(time.Hour)})
			}
			last := &rows[200]
			last.DeadlineAt = now.Add(-time.Second)
			ends := map[uuid.UUID]string{}
			h.srv.cfg.Store = bookedQueueStore{rows: &rows, ends: ends}
			if err := h.srv.SweepRunQueue(context.Background()); err != nil {
				t.Fatal(err)
			}
			reason, action, ended := types.RunEndScheduledRunsOff, "run.queue.start", 201
			if on {
				reason, action, ended = types.RunEndQueueTimeout, "run.queue.expire", 1
			}
			if got := ends[last.RunID]; got != statusDetailQueuePrefix+string(reason) || len(ends) != ended {
				t.Errorf("the 201st run ended %q and %d ended, want %s and %d", got, len(ends), reason, ended)
			}
			var actions []string
			for _, ev := range h.audit.snapshot() {
				if ev.RunID != nil && *ev.RunID == last.RunID {
					actions = append(actions, ev.Action)
				}
			}
			if !slices.Equal(actions, []string{action}) {
				t.Errorf("the 201st run's audit rows are %v, want one %s", actions, action)
			}
		})
	}
}
