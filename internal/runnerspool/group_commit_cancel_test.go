// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerspool

import (
	"context"
	"errors"
	"testing"
	"time"
)

func replayed(t *testing.T, s *Spool) int {
	t.Helper()
	n := 0
	if err := s.Replay(context.Background(), each(func(Record) error { n++; return nil })); err != nil {
		t.Fatal(err)
	}
	return n
}

func within(t *testing.T, what string, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return", what)
		return nil
	}
}

// An appender cancelled while it waits for the commit is released with its own context's error, its
// record is not written, and the appender queued beside it is committed once.
func TestACancelledAppenderLeavesAndTheLiveOneIsCommittedOnce(t *testing.T) {
	s, _, id := testSpool(t)
	s.commitSem <- struct{}{} // a commit in progress
	cancelled, cancel := context.WithCancel(context.Background())
	gone, live := make(chan error, 1), make(chan error, 1)
	go func() { gone <- s.Append(cancelled, decision(id)) }()
	waitQueued(t, s, 1)
	go func() { live <- s.Append(context.Background(), decision(id)) }()
	waitQueued(t, s, 2)

	cancel()
	if err := within(t, "the cancelled appender", gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled append = %v, want context.Canceled", err)
	}
	waitQueued(t, s, 1)
	<-s.commitSem
	if err := within(t, "the live appender", live); err != nil {
		t.Fatalf("live append = %v, want nil", err)
	}
	if n := replayed(t, s); n != 1 {
		t.Fatalf("replayed %d records, want the live appender's one", n)
	}
}

// The appender that commits a batch may be cancelled once it holds the batch: both appenders are in the batch
// before the cancel, so each waits for the batch's outcome and both records are written.
func TestACommitterCancelledMidBatchDoesNotFailTheOthers(t *testing.T) {
	for _, cancelFirst := range []bool{true, false} {
		s, _, id := testSpool(t)
		s.sem <- struct{}{} // the file lock is busy, so the batch waits inside the commit
		semHeld := true
		t.Cleanup(func() {
			if semHeld {
				<-s.sem
			}
		})
		s.commitSem <- struct{}{}
		ctxs := make([]context.Context, 2)
		cancels := make([]context.CancelFunc, 2)
		outs := make([]chan error, 2)
		for i := range outs {
			ctxs[i], cancels[i] = context.WithCancel(context.Background())
			outs[i] = make(chan error, 1)
			go func() { outs[i] <- s.Append(ctxs[i], decision(id)) }()
			waitQueued(t, s, i+1)
		}
		<-s.commitSem
		waitQueued(t, s, 0) // one of the two took the batch and is waiting for the file lock

		cancelled, live := 0, 1
		if !cancelFirst {
			cancelled, live = 1, 0
		}
		cancels[cancelled]()
		<-s.sem
		semHeld = false
		if err := within(t, "the live appender", outs[live]); err != nil {
			t.Fatalf("cancelFirst=%v: live append = %v, want nil", cancelFirst, err)
		}
		if err := within(t, "the cancelled appender", outs[cancelled]); err != nil {
			t.Fatalf("cancelFirst=%v: cancelled append = %v, want nil (its record was already in the batch)", cancelFirst, err)
		}
		if n := replayed(t, s); n != 2 {
			t.Fatalf("cancelFirst=%v: replayed %d records, want both", cancelFirst, n)
		}
	}
}
