// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"
	"time"
)

// TestPauseFlush_BoundedAndRecorded: the flush is bounded, its outcome is recorded on the run.pause row, and a flush
// that fails or times out still pauses.
func TestPauseFlush_BoundedAndRecorded(t *testing.T) {
	if flushSyncBound != 5*time.Second || bringBackExecBound > 15*time.Second {
		t.Fatalf("bounds: sync %v stop %v, want 5s and inside the 15s exec bound", flushSyncBound, bringBackExecBound)
	}
	for _, tc := range []struct {
		name string
		set  func(*stopFixture)
		mode flushMode
		want string
	}{
		{"sync ok", func(*stopFixture) {}, flushSync, flushOK},
		{"stop ok", func(*stopFixture) {}, flushStop, flushOK},
		{"stop leaves processes", func(f *stopFixture) { f.sr.flushOut = "left: 42\n" }, flushStop, flushFailed},
		{"not the idle", func(f *stopFixture) { f.sr.pid1 = "node\x00agent.js\x00" }, flushSync, flushUnsupported},
	} {
		f := newStopFixture(t)
		tc.set(f)
		if got := f.srv.flushAgent(context.Background(), f.run, tc.mode); got != tc.want {
			t.Errorf("%s: flush = %q, want %q", tc.name, got, tc.want)
		}
	}

	// A hung flush times out at its bound, and the pause still lands with the outcome on its row.
	f := newStopFixture(t)
	f.sr.execHang = true
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if got := f.srv.flushAgent(ctx, f.run, flushSync); got != flushTimeout {
		t.Fatalf("hung flush = %q, want timeout", got)
	}
	f.sr.execHang = false
	f.sr.flushOut = "left: 7\n"
	f.stop(t)
	ev := f.audit.eventsFor(f.run.ID, "run.pause")
	if len(ev) != 1 || leaseAuditData(t, ev[0])["flush"] != flushFailed {
		t.Fatalf("run.pause rows %+v, want one recording the failed flush", ev)
	}
}
