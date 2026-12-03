// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// offsetChunks is a chunk store that records each chunk's capture offset and fails the writes failFn names.
type offsetChunks struct {
	mu     sync.Mutex
	calls  int
	failFn func(call int) bool
	rows   []struct {
		gen, start int64
		b          []byte
	}
}

func (f *offsetChunks) AppendRunOutputChunk(_ context.Context, _ uuid.UUID, _ string, b []byte, gen, start int64, _ int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.failFn != nil && f.failFn(f.calls) {
		return false, errors.New("store down")
	}
	f.rows = append(f.rows, struct {
		gen, start int64
		b          []byte
	}{gen, start, bytes.Clone(b)})
	return true, nil
}

func (f *offsetChunks) ReadRunOutputChunks(context.Context, uuid.UUID, int) (store.RunOutputChunks, error) {
	return store.RunOutputChunks{}, nil
}

// TestChunkQueue_FailedMiddlePieceAndOverflowKeepOffsets: a piece fails, writes come in meanwhile, and the queue
// overflows. Every stored chunk's (capture_gen, start_off) still matches the bytes the capture held at that offset.
func TestChunkQueue_FailedMiddlePieceAndOverflowKeepOffsets(t *testing.T) {
	f, _ := miscCovOutFixture(t)
	fake := &offsetChunks{}
	q := &chunkQueue{s: f.srv, run: uuid.New(), st: fake, keep: 1 << 10, gen: 7, running: true}
	var all []byte
	add := func(n int) {
		p := make([]byte, n)
		for i := range p {
			pos := len(all) + i
			p[i] = byte(pos ^ pos>>8 ^ pos>>16)
		}
		all = append(all, p...)
		q.add(p)
	}

	add(2*runOutputChunkMax + 100)
	fake.failFn = func(call int) bool { return call == 2 }
	if err := q.flush(t.Context()); err == nil {
		t.Fatal("the failing piece did not fail the flush")
	}
	add(50) // written meanwhile: the failed piece and the rest come back ahead of it
	fake.failFn = nil
	if err := q.flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	fake.failFn = func(int) bool { return true }
	add(runOutputChunkQueueMax + 500) // overflows the queue: its front is dropped
	_ = q.flush(t.Context())
	add(1000)
	fake.failFn = nil
	if err := q.flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	end := int64(0)
	dropped := false
	for i, row := range fake.rows {
		if row.gen != 7 {
			t.Fatalf("row %d has generation %d, want the queue's 7", i, row.gen)
		}
		if row.start < end {
			t.Fatalf("row %d starts at %d, before the %d the last row ended: offsets went backwards", i, row.start, end)
		}
		if row.start > end {
			dropped = true
		}
		if !bytes.Equal(row.b, all[row.start:row.start+int64(len(row.b))]) {
			t.Fatalf("row %d at offset %d does not hold the capture's bytes there", i, row.start)
		}
		end = row.start + int64(len(row.b))
	}
	if end != int64(len(all)) || !dropped {
		t.Fatalf("rows end at %d of %d written, dropped=%v: want the newest bytes kept and the overflow showing as a jump", end, len(all), dropped)
	}
}
