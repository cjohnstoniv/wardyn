// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

func openForward(s *Substrate) error {
	id := uuid.New()
	return s.forwardOpen(&Link{}, nil, nil, id, runnerwire.Open{Kind: runnerwire.KindOutput, Target: id.String()})
}

// Sink-less output opens across many run ids stay within the tracked-run and concurrent-lookup limits: each open
// returns at once, and a run beyond the limit makes no entry and no store read.
func TestForwardOpenBoundsPendingRunsAndLookups(t *testing.T) {
	oldPending, oldAttempts := forwardMaxPending, forwardMaxAttempts
	forwardMaxPending, forwardMaxAttempts = 4, 2
	t.Cleanup(func() { forwardMaxPending, forwardMaxAttempts = oldPending, oldAttempts })

	var reads atomic.Int32
	release := make(chan struct{})
	s := New(uuid.NewString(), &Link{}, Options{RunOutputLauncher: func(ctx context.Context, _ uuid.UUID) (OutputLauncher, error) {
		reads.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return OutputLauncher{State: LauncherNone}, nil
	}})
	t.Cleanup(func() { close(release) })

	done := make(chan error, 1)
	go func() {
		for range 10 {
			if err := openForward(s); err != runnerwire.ErrOpenCapacity {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("an open was not answered capacity: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an open waited on the occupied lookup slots")
	}

	s.mu.Lock()
	pending := len(s.forwards)
	s.mu.Unlock()
	check(t, pending == forwardMaxPending, "tracked runs must stop at the limit")
	eventually(t, func() bool { return reads.Load() == int32(forwardMaxAttempts) }, 2*time.Second, "launcher reads must reach the attempt limit")
	time.Sleep(50 * time.Millisecond)
	check(t, reads.Load() == int32(forwardMaxAttempts), "launcher reads exceeded the attempt limit")
}

// An entry that no open touches leaves on its own timer, with no later open to sweep it.
func TestForwardEntriesExpireWithoutAnotherOpen(t *testing.T) {
	shorten(t, &forwardWaitCeiling, 100*time.Millisecond)
	s := New(uuid.NewString(), &Link{}, Options{RunOutputLauncher: func(context.Context, uuid.UUID) (OutputLauncher, error) {
		return OutputLauncher{State: LauncherNone}, nil
	}})
	check(t, openForward(s) != nil, "the open was not answered")
	eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.forwards) == 0
	}, 3*time.Second, "the idle entry stayed after the ceiling")
}
