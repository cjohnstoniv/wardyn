// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// cloneBuf copies a line buffer so a feed can be tried on it.
func cloneBuf(b lineBuf) lineBuf {
	b.items, b.part = slices.Clone(b.items), slices.Clone(b.part)
	return b
}

// held is how many events the buffer will have queued once its partial line goes out.
func (b *lineBuf) held() int { return len(b.items) + slot(len(b.part)) }

// fit follows feed exactly: whatever state the buffer is in (a pending restart, a gap that flushes a partial line,
// a long line that splits, a replayed prefix), the prefix it returns never takes the buffer past the event bound
// and is the longest that does not.
func TestLineBuf_FitCountsEveryEventFeedQueues(t *testing.T) {
	rnd := rand.New(rand.NewPCG(7, 11))
	now := time.Now()
	for n := range 3000 {
		var b lineBuf
		if rnd.IntN(4) == 0 { // a partial line about to split
			b.feed(0, slices.Repeat([]byte("x"), runOutputStreamMaxLine-1-rnd.IntN(4)), now, true, "trimmed")
		} else {
			seed := make([]byte, rnd.IntN(40))
			for i := range seed {
				seed[i] = "ab\n"[rnd.IntN(3)]
			}
			b.feed(0, seed, now, true, "trimmed")
		}
		if rnd.IntN(4) == 0 {
			b.discard()
			b.restarts = true
		}
		b.items = append(b.items, make([]streamItem, max(0, runOutputStreamEvents-b.held()-rnd.IntN(30)))...)
		start := max(0, b.next+int64([]int{-5, 0, 0, 7}[rnd.IntN(4)]))
		p := make([]byte, 1+rnd.IntN(3000))
		for i := range p {
			p[i] = "abcd\n"[rnd.IntN(5)]
		}
		if rnd.IntN(5) == 0 {
			p = slices.Repeat([]byte("x"), 2*runOutputStreamMaxLine+rnd.IntN(50)) // splits
		}
		got := b.fit(start, p)
		before := cloneBuf(b)
		if len(got) > 0 { // an empty fit feeds nothing
			b.feed(start, got, now, true, "trimmed")
		}
		if b.held() > runOutputStreamEvents {
			t.Fatalf("case %d: %d events held after feeding %d of %d bytes, bound %d", n, b.held(), len(got), len(p), runOutputStreamEvents)
		}
		if len(got) < len(p) {
			before.feed(start, p[:len(got)+1], now, true, "trimmed")
			if before.held() <= runOutputStreamEvents {
				t.Fatalf("case %d: fit stopped at %d of %d bytes though one more fits (%d events held)", n, len(got), len(p), before.held())
			}
		}
	}
}

// An empty capture's transitions are not a fit's: it starts the buffer at its total, and with a restart pending it
// queues the one gap that says so.
func TestLineBuf_EmptyFeedStartsAtItsTotal(t *testing.T) {
	var b lineBuf
	b.feed(7, nil, time.Now(), true, "trimmed")
	if !b.started || b.next != 7 || b.first != 7 || len(b.items) != 0 {
		t.Fatalf("a fresh buffer fed nothing at 7: started %v next %d first %d items %d", b.started, b.next, b.first, len(b.items))
	}
	var r lineBuf
	r.restarts = true
	r.feed(7, nil, time.Now(), true, "trimmed")
	if !r.started || r.next != 7 || len(r.items) != 1 || r.items[0].reason != "restarted" || !r.gaps || r.restarts {
		t.Fatalf("a pending restart fed nothing at 7: %+v", r)
	}
}
