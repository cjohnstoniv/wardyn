// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"context"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gateRecorder records every event, and holds a summary row's Record until release is closed.
type gateRecorder struct {
	syncRecorder
	entered chan struct{}
	release chan struct{}
}

func newGateRecorder() *gateRecorder {
	return &gateRecorder{entered: make(chan struct{}, 4), release: make(chan struct{})}
}

func (g *gateRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if ev.Action == CoalesceAction {
		g.entered <- struct{}{}
		<-g.release
	}
	return g.syncRecorder.Record(ctx, ev)
}

func summaries(g *gateRecorder) int {
	n := 0
	for _, ev := range g.events() {
		if ev.Action == CoalesceAction {
			n++
		}
	}
	return n
}

// Flush returns only after a summary a closing timer or an eviction already claimed has been written, so a
// graceful shutdown does not close the pool under it.
func TestDenialCoalescerFlushWaitsForAClaimedSummary(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    *DenialCoalescer
		// trigger starts the summary write and returns a function that waits for the caller it ran in.
		trigger func(t *testing.T, rec Recorder, ctx context.Context) (wait func())
	}{
		{
			name: "closed window",
			c:    &DenialCoalescer{Window: 50 * time.Millisecond}, // wide enough that both records land in one window under -race
			trigger: func(t *testing.T, rec Recorder, ctx context.Context) func() {
				for range 2 {
					if err := rec.Record(ctx, denial("sub-a", "runs.image", "byoi_user")); err != nil {
						t.Fatal(err)
					}
				}
				return func() {}
			},
		},
		{
			name: "evicted window",
			c:    &DenialCoalescer{MaxKeys: 1},
			trigger: func(t *testing.T, rec Recorder, ctx context.Context) func() {
				for range 2 {
					if err := rec.Record(ctx, denial("sub-a", "runs.image", "byoi_user")); err != nil {
						t.Fatal(err)
					}
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = rec.Record(ctx, denial("sub-b", "runs.image", "byoi_user"))
				}()
				return func() { <-done }
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := newGateRecorder()
			rec := chain(inner, tc.c)
			ctx := WithDryRun(context.Background())
			wait := tc.trigger(t, rec, ctx)
			select {
			case <-inner.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the summary write never started")
			}
			flushed := make(chan struct{})
			go func() {
				tc.c.Flush(context.Background())
				close(flushed)
			}()
			select {
			case <-flushed:
				t.Fatal("Flush returned while a claimed summary was still being written")
			case <-time.After(100 * time.Millisecond):
			}
			close(inner.release)
			select {
			case <-flushed:
			case <-time.After(5 * time.Second):
				t.Fatal("Flush did not return after the summary was written")
			}
			wait()
			if n := summaries(inner); n != 1 {
				t.Fatalf("summary rows = %d, want 1", n)
			}
		})
	}
}
