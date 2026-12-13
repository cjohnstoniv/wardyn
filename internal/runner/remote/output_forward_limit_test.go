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

// Sink-less output opens across many run ids stay within the tracked-run and concurrent-lookup limits: each open
// returns at once, a run beyond the limit makes no entry and no store read, and entries age out with no later open.
func TestForwardOpenBoundsPendingRunsAndLookups(t *testing.T) {
	shorten(t, &forwardWaitCeiling, 200*time.Millisecond)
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

	open := func() error {
		id := uuid.New()
		return s.forwardOpen(&Link{}, nil, nil, id, runnerwire.Open{Kind: runnerwire.KindOutput, Target: id.String()})
	}
	done := make(chan error, 1)
	go func() {
		for range 10 {
			if err := open(); err != runnerwire.ErrOpenCapacity {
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

	// The ceiling passes with no further open: the attempts end (their context's 5 s bound is far off, so release
	// them) and the idle entries leave on their own.
	release <- struct{}{}
	release <- struct{}{}
	eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.forwards) == 0
	}, 3*time.Second, "idle entries stayed after the ceiling")
}
