// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type countingMasker struct {
	failingSweeps
	passes atomic.Int32
}

func (c *countingMasker) MaskListSourceCredentials(context.Context) error {
	c.passes.Add(1)
	return nil
}

// The mask pass runs again each interval on the replica that runs it, leader or not.
func TestListCredMaskerRepeats(t *testing.T) {
	m := &countingMasker{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); runListCredMasker(ctx, m, time.Millisecond) }()
	deadline := time.Now().Add(5 * time.Second)
	for m.passes.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if m.passes.Load() < 3 {
		t.Fatalf("passes = %d, want at least 3", m.passes.Load())
	}
}

// slowMasker takes a while over each mask pass and counts the passes that finished.
type slowMasker struct {
	failingSweeps
	done atomic.Int32
}

func (m *slowMasker) MaskListSourceCredentials(context.Context) error {
	time.Sleep(50 * time.Millisecond)
	m.done.Add(1)
	return nil
}

// The first mask pass has finished when startEgressListRefresher returns, so boot does not go on to serve before a
// restarted replica holds the masks of the live versions.
func TestListCredMaskerFirstPassBeforeServe(t *testing.T) {
	m := &slowMasker{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startEgressListRefresher(ctx, nil, m, nil)
	if n := m.done.Load(); n != 1 {
		t.Fatalf("mask passes finished when start returned = %d, want 1", n)
	}
}
