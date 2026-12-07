// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package keysetwalk reads a queue held in (time, id) order a bounded number of pages a tick, in two lanes, so rows
// that stay in the queue because they keep failing cannot keep the rows behind them from a turn, however many there
// are, and are themselves tried again.
//
// The forward lane reads on from its position, the last row it read, and never goes back. The retry lane reads the
// rows at or before the forward position again, in rounds: a round starts at the front, reads up to where the forward
// position stood when the round began, and ends there; the tick after it ends starts the next. Of a tick's pages the
// forward lane takes at least pages-retryPages and the retry lane at least retryPages while its round has rows. A
// retry read that runs past the round's end hands the rows after the forward position to the forward lane, and the
// pages the retry lane leaves once its round ends go to the forward lane too, so a tick with nothing to retry reads
// pages*size rows forward.
//
// A caller may also name rows at or before the forward position that must not wait for a retry round (rows new since
// the position passed their place): the tick's first forward read (first) returns them ahead of the rows after the
// position, and the retry lane skips them that tick.
//
// The bound, for ticks whose reads succeed, with f = (pages-retryPages)*size and r = retryPages*size:
//   - A row ahead of the forward position is read within ceil(n/(f-e)) ticks, n being the rows from the position up to
//     and including it (one made between the two meanwhile counts) and e the most rows a first read returns at or
//     before the position (0 without first, at most size). The rows the forward lane has passed are behind it and are
//     not counted, so this does not grow with the rows that keep failing.
//   - A row first returns is read on the next tick when fewer than size such rows sort before it.
//   - A round that meets m rows ends within ceil(m/r)+1 ticks. A row at or before the forward position is read within
//     two rounds, the one under way and the next, which reaches to the position again.
//
// The positions live in memory (Lanes), so a restart reads from the front. A row may be read once by each lane, by two
// processes, or again after a restart, so a caller's visit must be safe to repeat; one tick never reads a row twice.
package keysetwalk

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Key is a row's place in the order: its time, then its id. The zero Key is the front.
type Key struct {
	At time.Time
	ID uuid.UUID
}

// After reports whether k sorts after o.
func (k Key) After(o Key) bool {
	return k.At.After(o.At) || (k.At.Equal(o.At) && bytes.Compare(k.ID[:], o.ID[:]) > 0)
}

// Front reports whether k is the front of the order.
func (k Key) Front() bool { return k.At.IsZero() && k.ID == uuid.Nil }

// Lanes is where one queue's two lanes stand between ticks. The zero value starts both at the front.
type Lanes struct {
	mu    sync.Mutex
	fwd   Key // the last row the forward lane read
	retry Key // the last row the round under way read; the front when no round is under way
	edge  Key // where the round under way ends: the forward position when it began
}

// Walk is one tick over the queue: read(after, limit) answers up to limit rows after the key in order, key gives a
// row's Key, and visit is each row's turn. first, when not nil, answers the tick's first forward read in place of read:
// the rows read would, preceded, in the same order, by rows at or before the key that must be read at once. Walk reads
// at most pages pages of size rows, at least retryPages of them in the retry lane while its round has rows; retryPages
// must be at least 1 and less than pages. It stops at the first read that fails, keeping the positions reached, and
// returns that error.
func Walk[T any](ctx context.Context, l *Lanes, pages, retryPages, size int,
	read, first func(ctx context.Context, after Key, limit int) ([]T, error), key func(T) Key, visit func(T)) error {
	l.mu.Lock()
	fwd, retry, edge := l.fwd, l.retry, l.edge
	l.mu.Unlock()
	if retry.Front() {
		edge = fwd // a round begins, up to the forward position before this tick moves it
	}
	used, caught := 0, false
	early := map[uuid.UUID]bool{} // rows first returned at or before the forward position: read this tick already
	var err error
	forward := func() {
		rd := read
		if used == 0 && first != nil {
			rd = first
		}
		var rows []T
		if rows, err = rd(ctx, fwd, size); err != nil {
			return
		}
		used++
		for _, row := range rows {
			if k := key(row); !k.After(fwd) {
				early[k.ID] = true
			}
			visit(row)
		}
		if n := len(rows); n > 0 && key(rows[n-1]).After(fwd) {
			fwd = key(rows[n-1])
		}
		caught = len(rows) < size // nothing more ahead of the position now
	}
	for !caught && err == nil && used < pages-retryPages && ctx.Err() == nil {
		forward()
	}
	for err == nil && !edge.Front() && used < pages && ctx.Err() == nil {
		var rows []T
		if rows, err = read(ctx, retry, size); err != nil {
			break
		}
		used++
		ended := len(rows) < size
		for _, row := range rows {
			switch k := key(row); {
			case !k.After(edge):
				if !early[k.ID] {
					visit(row)
				}
				retry = k
			case k.After(fwd): // the forward lane's next row, which this read reached first
				visit(row)
				fwd, ended = k, true
			default: // past the round's end, and read by the forward lane already
				ended = true
			}
		}
		if len(rows) < size {
			caught = true // the read ran out: nothing more after the forward position either
		}
		if ended {
			retry, edge = Key{}, Key{}
			break
		}
	}
	for !caught && err == nil && used < pages && ctx.Err() == nil {
		forward() // the pages the retry lane left
	}
	l.mu.Lock()
	l.fwd, l.retry, l.edge = fwd, retry, edge
	l.mu.Unlock()
	return err
}
