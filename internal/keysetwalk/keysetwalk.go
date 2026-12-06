// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package keysetwalk reads a queue held in (time, id) order a bounded number of pages a tick, in two lanes, so rows
// that stay in the queue because they keep failing cannot keep the rows behind them from a turn, however many there
// are, and are themselves tried again.
//
// The forward lane reads on from its position, the last row it read, and never goes back. The retry lane reads the
// rows at or before the forward position again, in rounds: a round starts at the front, reads up to where the forward
// position stood when the round began, and ends there; the tick after it ends starts the next. Of a tick's pages the
// forward lane takes at most pages-retryPages and the retry lane the rest, at least retryPages.
//
// The bound, for ticks whose reads succeed, with f = (pages-retryPages)*size and r = retryPages*size:
//   - A row ahead of the forward position is read within ceil(n/f) ticks, n being the rows from the position up to and
//     including it (one made between the two meanwhile counts). The rows the forward lane has passed are behind it and
//     are not counted, so this does not grow with the rows that keep failing.
//   - A round that meets m rows ends within ceil(m/r)+1 ticks. A row at or before the forward position is read within
//     two rounds, the one under way and the next, which reaches to the position again.
//
// The positions live in memory (Lanes), so a restart reads from the front. A row may be read once by each lane, by two
// processes, or again after a restart, so a caller's visit must be safe to repeat.
package keysetwalk

import (
	"bytes"
	"context"
	"slices"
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
// row's Key, and visit is each row's turn. It reads at most pages pages of size rows, at least retryPages of them in the
// retry lane, which must be at least 1 and less than pages. It stops at the first read that fails, keeping the
// positions reached, and returns that error.
func Walk[T any](ctx context.Context, l *Lanes, pages, retryPages, size int,
	read func(ctx context.Context, after Key, limit int) ([]T, error), key func(T) Key, visit func(T)) error {
	l.mu.Lock()
	fwd, retry, edge := l.fwd, l.retry, l.edge
	l.mu.Unlock()
	if retry.Front() {
		edge = fwd // a round begins, up to the forward position before this tick moves it
	}
	used := 0
	var err error
	for used < pages-retryPages && ctx.Err() == nil {
		var rows []T
		if rows, err = read(ctx, fwd, size); err != nil {
			break
		}
		used++
		for _, row := range rows {
			visit(row)
		}
		if len(rows) > 0 {
			fwd = key(rows[len(rows)-1])
		}
		if len(rows) < size {
			break // caught up: nothing more ahead of the position now
		}
	}
	for err == nil && !edge.Front() && used < pages && ctx.Err() == nil {
		var rows []T
		if rows, err = read(ctx, retry, size); err != nil {
			break
		}
		used++
		end := slices.IndexFunc(rows, func(row T) bool { return key(row).After(edge) })
		ended := end >= 0 || len(rows) < size
		if end >= 0 {
			rows = rows[:end]
		}
		for _, row := range rows {
			visit(row)
		}
		if ended {
			retry, edge = Key{}, Key{}
			break
		}
		retry = key(rows[len(rows)-1])
	}
	l.mu.Lock()
	l.fwd, l.retry, l.edge = fwd, retry, edge
	l.mu.Unlock()
	return err
}
