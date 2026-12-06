// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package keysetwalk

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The due sweep's shape: ten pages of 50 a tick, two of them kept for the retry lane.
const (
	testPages, testRetry, testSize = 10, 2, 50
	fwdRows, retryRows             = (testPages - testRetry) * testSize, testRetry * testSize
)

// item is one row of a simulated queue. A visit fails while fails is not 0 (a negative fails always does), and a
// visit that does not fail takes the row out of the queue, as a booking advances a schedule out of the due list. A
// fresh row is one the queue's first read returns wherever it sorts, as the due list's does a schedule just made.
type item struct {
	key     Key
	fails   int
	fresh   bool
	visits  []int // the ticks it was read on
	settled int   // the tick it left the queue on, 0 while it stays
}

// queue is the simulated store: its rows in key order, the reads each tick made and the tick under way.
type queue struct {
	items []*item
	next  int // the next row's time, so every row made later sorts after every row before it
	tick  int
	reads map[int]int
	fail  error // the next read's answer once set
	first bool  // walk passes the first read, which returns the fresh rows at or before the key too
}

func newQueue() *queue { return &queue{reads: map[int]int{}} }

// add puts n rows at the tail, each failing fails times.
func (q *queue) add(n, fails int) []*item {
	var out []*item
	for range n {
		q.next++
		it := &item{key: Key{At: time.Unix(int64(q.next), 0).UTC(), ID: uuid.New()}, fails: fails}
		q.items = append(q.items, it)
		out = append(out, it)
	}
	return out
}

// insertAt puts one row at at, wherever that sorts, failing fails times.
func (q *queue) insertAt(at time.Time, fails int, fresh bool) *item {
	it := &item{key: Key{At: at, ID: uuid.New()}, fails: fails, fresh: fresh}
	i, _ := slices.BinarySearchFunc(q.items, it, func(a, b *item) int {
		if a.key.After(b.key) {
			return 1
		}
		return -1
	})
	q.items = slices.Insert(q.items, i, it)
	return it
}

func (q *queue) read(_ context.Context, after Key, limit int) ([]*item, error) {
	return q.readFresh(after, limit, false)
}

func (q *queue) readFresh(after Key, limit int, fresh bool) ([]*item, error) {
	q.reads[q.tick]++
	if q.fail != nil {
		err := q.fail
		q.fail = nil
		return nil, err
	}
	var out []*item
	for _, it := range q.items {
		if it.settled == 0 && (it.key.After(after) || (fresh && it.fresh)) && len(out) < limit {
			out = append(out, it)
		}
	}
	return out, nil
}

func (q *queue) visit(it *item) {
	it.visits = append(it.visits, q.tick)
	if it.fails == 0 {
		it.settled = q.tick
		return
	}
	if it.fails > 0 {
		it.fails--
	}
}

// walk runs one tick and fails the test on a read error or on more reads than the tick may make.
func (q *queue) walk(t *testing.T, l *Lanes) {
	t.Helper()
	q.tick++
	var first func(context.Context, Key, int) ([]*item, error)
	if q.first {
		first = func(_ context.Context, after Key, limit int) ([]*item, error) { return q.readFresh(after, limit, true) }
	}
	if err := Walk(context.Background(), l, testPages, testRetry, testSize, q.read, first, func(it *item) Key { return it.key }, q.visit); err != nil {
		t.Fatal(err)
	}
	for _, it := range q.items {
		if n := len(it.visits); n > 1 && it.visits[n-1] == it.visits[n-2] {
			t.Fatalf("tick %d read row %v twice", q.tick, it.key.At.Unix())
		}
	}
	if q.reads[q.tick] > testPages {
		t.Fatalf("tick %d made %d reads; the bound is %d", q.tick, q.reads[q.tick], testPages)
	}
}

// behind is how many rows still in the queue sort at or before k.
func (q *queue) behind(k Key) (n int) {
	for _, it := range q.items {
		if it.settled == 0 && !it.key.After(k) {
			n++
		}
	}
	return n
}

func ceilDiv(a, b int) int { return (a + b - 1) / b }

// A healthy row behind 1500 that keep failing is read within ceil(1501/400) ticks, the forward lane's bound: the lane
// passes the failing rows once and does not come back to them.
func TestWalk_TailRowBehindFailingRowsIsReadWithinTheBound(t *testing.T) {
	q := newQueue()
	q.add(1500, -1)
	tail := q.add(1, 0)[0]
	var l Lanes
	bound := ceilDiv(1501, fwdRows)
	for range bound {
		q.walk(t, &l)
	}
	if tail.settled == 0 || tail.settled > bound {
		t.Fatalf("the tail row was read on ticks %v; want it settled within %d ticks", tail.visits, bound)
	}
}

// A row the forward lane read and that failed once is read again by the next tick's retry round, at the front, while
// the forward lane is still busy with the rows that keep failing behind it.
func TestWalk_EarlyRowIsReadAgainWhileTheForwardLaneIsBusy(t *testing.T) {
	q := newQueue()
	early := q.add(1, 1)[0]
	q.add(1500, -1)
	var l Lanes
	q.walk(t, &l)
	q.walk(t, &l)
	if !slices.Equal(early.visits, []int{1, 2}) || early.settled != 2 {
		t.Fatalf("the early row was read on ticks %v, settled on %d; want read on 1 and 2 and settled on 2", early.visits, early.settled)
	}
}

// A retry round ends where the forward position stood when it began, even while the forward lane passes 400 new rows
// a tick that all stay: the row at the front that fails twice is read again in the next round and goes through, within
// two rounds of 301 rows each (ceil(301/100)+1 ticks a round) of its second read.
func TestWalk_RoundEndsWhileTheForwardLaneKeepsPassingRowsThatStay(t *testing.T) {
	q := newQueue()
	front := q.add(1, 2)[0]
	q.add(300, -1)
	var l Lanes
	for range 12 {
		q.walk(t, &l)
		q.add(fwdRows, -1)
	}
	if len(front.visits) < 3 || front.settled == 0 || front.settled-front.visits[1] > 2*(ceilDiv(301, retryRows)+1) {
		t.Fatalf("the front row was read on ticks %v, settled on %d; want it read again within two rounds and settled", front.visits, front.settled)
	}
}

// Once the forward lane has passed 3000 rows that keep failing, a row made after them is read on the next tick: the
// rows behind the forward position do not delay it, however many they are.
func TestWalk_NewRowIsNotDelayedByTheRowsBehind(t *testing.T) {
	q := newQueue()
	q.add(3000, -1)
	var l Lanes
	for range ceilDiv(3000, fwdRows) + 1 {
		q.walk(t, &l)
	}
	fresh := q.add(1, 0)[0]
	q.walk(t, &l)
	if fresh.settled != q.tick {
		t.Fatalf("the new row was read on ticks %v at tick %d; want it settled at once", fresh.visits, q.tick)
	}
}

// Under load that keeps the forward lane busy every tick (400 new rows a tick, as many as it reads), with 1500 rows
// that keep failing and some that fail a few times, every row keeps to the stated bound: a row ahead of the forward
// position is first read within ceil(n/400) ticks, a row read and still there is read again within two retry rounds of
// at most ceil(m/100)+1 ticks each, no row is read twice in one tick, and no tick makes more than 10 reads.
func TestWalk_EveryRowKeepsTheBoundUnderSustainedLoad(t *testing.T) {
	q := newQueue()
	var l Lanes
	firstBy := map[*item]int{} // the tick by which the forward lane must first read the row
	// arrive adds rows at the tail before the next tick: each is the n-th row ahead of the forward position.
	arrive := func(n, fails int) {
		ahead := 0
		for _, it := range q.items {
			if it.settled == 0 && it.key.After(l.fwd) {
				ahead++
			}
		}
		for i, it := range q.add(n, fails) {
			firstBy[it] = q.tick + ceilDiv(ahead+i+1, fwdRows)
		}
	}
	arrive(1500, -1)
	maxBehind := 0
	const ticks = 120
	for tick := 1; tick <= ticks; tick++ {
		if tick > 1 {
			arrive(fwdRows-10, 0)
			arrive(5, 3)  // fail three times, then go through
			arrive(5, -1) // keep failing
		}
		maxBehind = max(maxBehind, q.behind(l.fwd))
		q.walk(t, &l)
		maxBehind = max(maxBehind, q.behind(l.fwd))
	}
	again := 2 * (ceilDiv(maxBehind, retryRows) + 1)
	for _, it := range q.items {
		if by, ok := firstBy[it]; ok && by <= ticks && (len(it.visits) == 0 || it.visits[0] > by) {
			t.Fatalf("row %v first read on ticks %v; want by tick %d", it.key.At.Unix(), it.visits, by)
		}
		for i := 1; i < len(it.visits); i++ {
			if it.visits[i] == it.visits[i-1] {
				t.Fatalf("row %v read twice on tick %d", it.key.At.Unix(), it.visits[i])
			}
			if gap := it.visits[i] - it.visits[i-1]; gap > again {
				t.Fatalf("row %v read on ticks %v: a gap of %d; want at most %d (rows behind up to %d)", it.key.At.Unix(), it.visits, gap, again, maxBehind)
			}
		}
		if n := len(it.visits); it.settled == 0 && n > 0 && ticks-it.visits[n-1] > again {
			t.Fatalf("row %v last read on tick %d of %d; want again within %d", it.key.At.Unix(), it.visits[n-1], ticks, again)
		}
	}
	recovered := 0
	for _, it := range q.items {
		if it.settled != 0 && len(it.visits) == 4 {
			recovered++
		}
	}
	if recovered == 0 {
		t.Fatal("no row that failed three times went through")
	}
}

// A read that fails stops the tick and keeps the positions reached; the next tick goes on from them.
func TestWalk_FailedReadKeepsThePositions(t *testing.T) {
	q := newQueue()
	rows := q.add(120, -1)
	var l Lanes
	q.walk(t, &l)
	pos := l.fwd
	if pos != rows[len(rows)-1].key {
		t.Fatalf("the forward position is %v after reading every row; want the last", pos.At.Unix())
	}
	q.fail = errors.New("store down")
	q.tick++
	if err := Walk(context.Background(), &l, testPages, testRetry, testSize, q.read, nil, func(it *item) Key { return it.key }, q.visit); err == nil {
		t.Fatal("a failed read answered nil")
	}
	if l.fwd != pos {
		t.Errorf("a failed read moved the forward position")
	}
	q.walk(t, &l)
	for _, it := range rows {
		if len(it.visits) != 2 {
			t.Fatalf("row %v read on ticks %v; want once before the failed read and once after", it.key.At.Unix(), it.visits)
		}
	}
}

// With nothing to retry, the pages the retry lane leaves are read forward: 2000 rows that all go through are read 500
// a tick, pages*size, not 400.
func TestWalk_UnusedRetryPagesAreReadForward(t *testing.T) {
	q := newQueue()
	rows := q.add(2000, 0)
	var l Lanes
	for tick := 1; tick <= 4; tick++ {
		q.walk(t, &l)
		settled := 0
		for _, it := range rows {
			if it.settled != 0 {
				settled++
			}
		}
		if want := tick * testPages * testSize; settled != want {
			t.Fatalf("after tick %d, %d rows read; want %d", tick, settled, want)
		}
	}
}

// A retry round that still has rows keeps its pages: with 300 rows behind the position that keep failing and 1000
// healthy ones ahead, each tick reads 100 of the failing ones again and 400 ahead.
func TestWalk_RetryRoundWithRowsKeepsItsPages(t *testing.T) {
	q := newQueue()
	failing := q.add(300, -1)
	var l Lanes
	q.walk(t, &l) // reads the 300, all of them failing, and catches up
	ahead := q.add(1000, 0)
	q.walk(t, &l)
	retried, read := 0, 0
	for _, it := range failing {
		if len(it.visits) == 2 {
			retried++
		}
	}
	for _, it := range ahead {
		if it.settled != 0 {
			read++
		}
	}
	if retried != retryRows || read != fwdRows {
		t.Fatalf("the tick retried %d and read %d ahead; want %d and %d", retried, read, retryRows, fwdRows)
	}
}

// A row made behind the forward position, which the forward lane has passed, is read on the next tick when the first
// read returns it, even with 1500 rows that keep failing ahead of it in the retry round. A retry round that starts that
// tick from the front does not read again a row the first read returned.
func TestWalk_FirstReadReachesARowMadeBehindThePosition(t *testing.T) {
	q := newQueue()
	q.first = true
	q.add(1500, -1)
	last := q.add(1, 0)[0]
	var l Lanes
	for range ceilDiv(1501, fwdRows) {
		q.walk(t, &l)
	}
	if l.fwd != last.key {
		t.Fatalf("the forward position is %v; want the last row", l.fwd.At.Unix())
	}
	for !l.retry.Front() {
		q.walk(t, &l) // until the round under way ends, so the next tick's round starts at the front
	}
	made := q.insertAt(last.key.At.Add(-time.Second/2), 1, true) // behind the position, failing once
	front := q.insertAt(time.Unix(0, 0).UTC(), -1, true)         // behind it too, at the front of the round
	q.walk(t, &l)
	q.walk(t, &l)
	if !slices.Equal(made.visits, []int{q.tick - 1, q.tick}) || made.settled != q.tick {
		t.Fatalf("the row made behind the position was read on ticks %v; want %d and %d", made.visits, q.tick-1, q.tick)
	}
	if !slices.Equal(front.visits, []int{q.tick - 1, q.tick}) {
		t.Fatalf("the row made at the front was read on ticks %v; want once on each of %d and %d", front.visits, q.tick-1, q.tick)
	}
}
