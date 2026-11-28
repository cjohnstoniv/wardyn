// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// creatorRun is a pending run of person with task, held to a limit of runs at once.
func creatorRun(person, task string, limit int) types.AgentRun {
	r := newRun(types.RunPending)
	r.CreatedBy, r.Task, r.ConcurrentRunLimit = person, task, limit
	return r
}

// Two starts at once by one person with a limit of one run: exactly one is inserted and the other is refused at
// the limit, whether both are assistant starts (a Compose and a Review session) or one is an ordinary run, and
// with the deployment cap on or off. Once the inserted run ends, the next start is admitted.
func TestPG_CreateRunHoldsTheCreatorsLimit(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	const assistantTask = "Assistant session"
	pairs := map[string][2]string{
		"compose and review":     {assistantTask, assistantTask},
		"ordinary and assistant": {"build the app", assistantTask},
	}
	for name, tasks := range pairs {
		for _, deploymentCap := range []int{0, 1000} {
			for round := range 10 {
				person := "carol-" + uuid.NewString()
				runs := [2]types.AgentRun{creatorRun(person, tasks[0], 1), creatorRun(person, tasks[1], 1)}
				var errs [2]error
				var start, done sync.WaitGroup
				start.Add(1)
				for i := range runs {
					done.Add(1)
					go func() {
						defer done.Done()
						start.Wait()
						_, errs[i] = st.CreateRunUnderCap(ctx, runs[i], deploymentCap)
					}()
				}
				start.Done()
				done.Wait()
				t.Cleanup(func() {
					_, _ = pool.Exec(context.Background(), `DELETE FROM agent_runs WHERE created_by = $1`, person)
				})
				admitted, refused := 0, 0
				for _, err := range errs {
					var lim *store.ConcurrentRunLimitError
					switch {
					case err == nil:
						admitted++
					case errors.As(err, &lim) && lim.Limit == 1 && lim.Active == 1:
						refused++
					default:
						t.Fatalf("%s, cap %d, round %d: %v", name, deploymentCap, round, err)
					}
				}
				if admitted != 1 || refused != 1 {
					t.Fatalf("%s, cap %d, round %d: %d admitted and %d refused, want exactly one of each", name, deploymentCap, round, admitted, refused)
				}
			}
		}
	}

	person := "carol-" + uuid.NewString()
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM agent_runs WHERE created_by = $1`, person) })
	first, err := st.CreateRun(ctx, creatorRun(person, assistantTask, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(ctx, creatorRun(person, "build the app", 1)); !errors.As(err, new(*store.ConcurrentRunLimitError)) {
		t.Fatalf("a second start at the limit = %v, want the limit refusal", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state = $2 WHERE id = $1`, first.ID, string(types.RunCompleted)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(ctx, creatorRun(person, "build the app", 1)); err != nil {
		t.Errorf("a start once the run ended = %v, want admitted", err)
	}
	if _, err := st.CreateRun(ctx, creatorRun(person, "no limit", 0)); err != nil {
		t.Errorf("a start that carries no limit = %v, want admitted", err)
	}
}

// A waiting run counts toward the person's limit: with a limit of one and a queue with room, an immediate start and
// a queued one at once, or two queued ones, insert exactly one run and refuse the other at the limit. A queued start
// after the person's run is going is refused too, and one with no limit waits as before.
func TestPG_CreateQueuedRunHoldsTheCreatorsLimit(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	p := queuePool(t, pg)
	queued := func(person string) func() error {
		return func() error {
			r := poolRun(p, types.RunQueued, person)
			r.ConcurrentRunLimit = 1
			now := time.Now()
			_, err := pg.CreateQueuedRun(ctx, r, store.RunQueueEntry{QueuedAt: now, DeadlineAt: now.Add(time.Hour)}, 10)
			return err
		}
	}
	immediate := func(person string) func() error {
		return func() error {
			_, err := pg.CreateRunUnderCap(ctx, creatorRun(person, "build the app", 1), 0)
			return err
		}
	}
	pairs := map[string][2]func(string) func() error{
		"immediate and queued": {immediate, queued},
		"queued and queued":    {queued, queued},
	}
	for name, pair := range pairs {
		for round := range 10 {
			person := "dana-" + uuid.NewString()
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM agent_runs WHERE created_by = $1`, person)
			})
			starts := [2]func() error{pair[0](person), pair[1](person)}
			var errs [2]error
			var start, done sync.WaitGroup
			start.Add(1)
			for i := range starts {
				done.Add(1)
				go func() {
					defer done.Done()
					start.Wait()
					errs[i] = starts[i]()
				}()
			}
			start.Done()
			done.Wait()
			admitted, refused := 0, 0
			for _, err := range errs {
				var lim *store.ConcurrentRunLimitError
				switch {
				case err == nil:
					admitted++
				case errors.As(err, &lim) && lim.Limit == 1 && lim.Active == 1:
					refused++
				default:
					t.Fatalf("%s, round %d: %v", name, round, err)
				}
			}
			if admitted != 1 || refused != 1 {
				t.Fatalf("%s, round %d: %d admitted and %d refused, want exactly one of each", name, round, admitted, refused)
			}
		}
	}

	person := "dana-" + uuid.NewString()
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM agent_runs WHERE created_by = $1`, person) })
	if err := immediate(person)(); err != nil {
		t.Fatal(err)
	}
	if err := queued(person)(); !errors.As(err, new(*store.ConcurrentRunLimitError)) {
		t.Fatalf("a queued start at the limit = %v, want the limit refusal", err)
	}
	now := time.Now()
	if _, err := pg.CreateQueuedRun(ctx, poolRun(p, types.RunQueued, person), store.RunQueueEntry{QueuedAt: now, DeadlineAt: now.Add(time.Hour)}, 10); err != nil {
		t.Errorf("a queued start that carries no limit = %v, want it to wait", err)
	}
}
