// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// slowRelease paces the stream's releases for one test, so a multi-release drain can be watched.
func slowRelease(t *testing.T, d time.Duration) {
	t.Helper()
	old := runOutputStreamRelease
	runOutputStreamRelease = d
	t.Cleanup(func() { runOutputStreamRelease = old })
}

// plantRow stores a final stdout row of the given number of 100-byte lines for the tail's capture, as a finished
// capture would, and returns its total.
func (m *memStream) plantRow(lines int, mutate func(*store.RunOutput)) int64 {
	return m.storeRow(m.finalRow(lines, mutate))
}

// finalRow is the row plantRow stores, built and not yet stored.
func (m *memStream) finalRow(lines int, mutate func(*store.RunOutput)) store.RunOutput {
	var sb strings.Builder
	for i := range lines {
		fmt.Fprintf(&sb, "%099d\n", i)
	}
	gen, total, now := m.srv.tailFor(m.id).gen, int64(sb.Len()), time.Now()
	row := store.RunOutput{RunID: m.id, Output: []byte(sb.String()), Source: "stdout", CapturedAt: &now, ClaimedAt: now, CaptureGen: &gen, TotalBytes: &total}
	if mutate != nil {
		mutate(&row)
	}
	return row
}

// storeRow stores row as the run's final row and returns its total.
func (m *memStream) storeRow(row store.RunOutput) int64 {
	m.mem.mu.Lock()
	m.mem.rows[m.id] = row
	m.mem.mu.Unlock()
	return *row.TotalBytes
}

// editRow changes the stored row in place, keeping its revision.
func (m *memStream) editRow(f func(*store.RunOutput)) {
	m.mem.mu.Lock()
	defer m.mem.mu.Unlock()
	row := m.mem.rows[m.id]
	f(&row)
	m.mem.rows[m.id] = row
}

// delivered is the output bytes in frames.
func delivered(t *testing.T, frames []outFrame) (n int) {
	t.Helper()
	for _, f := range frames {
		if f.event == "output" {
			n += len(f.line(t).Text)
		}
	}
	return n
}

// persistOff keeps the tail in memory, so the in-memory output store is the whole of what the stream reads.
func persistOff(c *Config) { c.RunOutputPersistOff = true }

// The row that authorized a release is checked at every release: when retention deletes it between two releases
// while a partial line is held, the held line, the queued lines and the unread rest are dropped and the stream ends
// incomplete, with no fallback to anything else.
func TestRunOutputStream_FinalRowDeletedBetweenReleasesEndsIncomplete(t *testing.T) {
	m := newMemStream(t, types.RunCompleted, persistOff)
	slowRelease(t, 100*time.Millisecond)
	total := m.plantRow(12*runOutputStreamPend/100, nil) // the byte budget splits a line at every release
	c := m.open(t, shortCtx(t, 30*time.Second), m.serve(t), "")
	frames := []outFrame{mustNext(t, c)}
	m.mem.mu.Lock()
	delete(m.mem.rows, m.id)
	m.mem.mu.Unlock()
	frames = append(frames, c.drain()...)
	last := frames[len(frames)-1]
	if last.event != "end" || last.end(t).Complete {
		t.Fatalf("last frame %+v, want an incomplete end", last)
	}
	if n := delivered(t, frames); n == 0 || int64(n) >= total {
		t.Fatalf("delivered %d of %d bytes, want some but not all", n, total)
	}
	for _, f := range frames {
		if f.event == "output" && !strings.HasSuffix(f.line(t).Text, "\n") {
			t.Fatalf("a partial line was released after its row was deleted: %+v", f)
		}
	}
}

// An incomplete mark written while the row is being delivered is read at the end: the stream ends incomplete,
// having delivered every byte.
func TestRunOutputStream_IncompleteMarkDuringDeliveryEndsIncomplete(t *testing.T) {
	m := newMemStream(t, types.RunCompleted, persistOff)
	slowRelease(t, 100*time.Millisecond)
	total := m.plantRow(6*runOutputStreamPend/100, nil)
	c := m.open(t, shortCtx(t, 30*time.Second), m.serve(t), "")
	frames := []outFrame{mustNext(t, c)}
	m.editRow(func(r *store.RunOutput) { r.Incomplete = true })
	frames = append(frames, c.drain()...)
	last := frames[len(frames)-1]
	if last.event != "end" || last.end(t).Complete || int64(delivered(t, frames)) != total {
		t.Fatalf("delivered %d of %d, last %+v, want every byte and an incomplete end", delivered(t, frames), total, last)
	}
}

// A row replaced by a later write while it is being fed is not the row that authorized the bytes already read: the
// stream ends incomplete.
func TestRunOutputStream_FinalRowReplacedMidDrainEndsIncomplete(t *testing.T) {
	m := newMemStream(t, types.RunCompleted, persistOff)
	slowRelease(t, 100*time.Millisecond)
	total := m.plantRow(6*runOutputStreamPend/100, nil)
	c := m.open(t, shortCtx(t, 30*time.Second), m.serve(t), "")
	frames := []outFrame{mustNext(t, c)}
	m.editRow(func(r *store.RunOutput) {
		later := r.CapturedAt.Add(time.Second)
		r.CapturedAt = &later
	})
	frames = append(frames, c.drain()...)
	last := frames[len(frames)-1]
	if last.event != "end" || last.end(t).Complete || int64(delivered(t, frames)) >= total {
		t.Fatalf("delivered %d of %d, last %+v, want an incomplete end before every byte", delivered(t, frames), total, last)
	}
}

// The settle bound is for waiting for a capture: a multi-release final row that arrives shortly before it expires is
// drained whole, and the stream ends complete.
func TestRunOutputStream_SettleBoundDoesNotCutAFinalRowThatArrivedInTime(t *testing.T) {
	m := newMemStream(t, types.RunCompleted, persistOff)
	slowRelease(t, 100*time.Millisecond)
	row := m.finalRow(8*runOutputStreamPend/100, nil) // built first: under -race the build alone can outlast the margin
	c := m.open(t, shortCtx(t, 30*time.Second), m.serve(t), "")
	time.Sleep(runOutputStreamSettle / 2) // the capture is still awaited
	total := m.storeRow(row)
	frames := c.drain()
	last := frames[len(frames)-1]
	if last.event != "end" || !last.end(t).Complete || int64(delivered(t, frames)) != total {
		t.Fatalf("delivered %d of %d, last %+v, want every byte and a complete end", delivered(t, frames), total, last)
	}
}

// countingRows is the in-memory output store with the row reader the database store has, counting the bytes the
// stream takes from the stored row.
type countingRows struct {
	*memRunOutputs
	mu                              sync.Mutex
	fetched, maxSlice, metas, fulls int
}

func (c *countingRows) GetRunOutput(ctx context.Context, id uuid.UUID) (store.RunOutput, bool, error) {
	c.mu.Lock()
	c.fulls++
	c.mu.Unlock()
	return c.memRunOutputs.GetRunOutput(ctx, id)
}

func (c *countingRows) GetRunOutputMeta(ctx context.Context, id uuid.UUID) (store.RunOutput, bool, error) {
	row, found, err := c.memRunOutputs.GetRunOutput(ctx, id)
	row.OutputLen, row.Output = len(row.Output), nil
	c.mu.Lock()
	c.metas++
	c.mu.Unlock()
	return row, found, err
}

func (c *countingRows) ReadRunOutputSlice(ctx context.Context, id uuid.UUID, capturedAt time.Time, from, limit int) ([]byte, bool, error) {
	row, found, err := c.memRunOutputs.GetRunOutput(ctx, id)
	if err != nil || !found || row.CapturedAt == nil || !row.CapturedAt.Equal(capturedAt) {
		return nil, false, err
	}
	if from >= len(row.Output) {
		return nil, true, nil
	}
	b := row.Output[from:min(len(row.Output), from+limit)]
	c.mu.Lock()
	c.fetched += len(b)
	c.maxSlice = max(c.maxSlice, len(b))
	c.mu.Unlock()
	return b, true, nil
}

// A multi-release final row is read a bounded slice at a time: the fence revalidates the row's metadata at every
// release and never fetches the stored output whole again. (With lines this short each byte is fetched once; a
// batch the event bound cuts short may fetch the unread end of its last slice again, which stays bounded.)
func TestRunOutputStream_FinalRowIsReadInBoundedSlices(t *testing.T) {
	var cr *countingRows
	m := newMemStream(t, types.RunCompleted, persistOff, func(c *Config) {
		cr = &countingRows{memRunOutputs: c.Store.(*memRunOutputs)}
		c.Store = cr
	})
	total := m.plantRow(8*runOutputStreamPend/100, nil)
	frames := m.open(t, shortCtx(t, 30*time.Second), m.serve(t), "").drain()
	last := frames[len(frames)-1]
	if last.event != "end" || !last.end(t).Complete || int64(delivered(t, frames)) != total {
		t.Fatalf("delivered %d of %d, last %+v, want every byte and a complete end", delivered(t, frames), total, last)
	}
	cr.mu.Lock()
	defer cr.mu.Unlock()
	if int64(cr.fetched) != total || cr.maxSlice > runOutputStreamRead || cr.metas < 4 || cr.fulls > 5 {
		t.Fatalf("fetched %d bytes of a %d-byte row (largest slice %d), %d metadata reads, %d full reads: want the row in slices of at most %d, a metadata read per release and no more than the opening's full reads",
			cr.fetched, total, cr.maxSlice, cr.metas, cr.fulls, runOutputStreamRead)
	}
}

// A finished, empty memory tail whose reader's cursor is ahead of it or names another capture restarts the stream on
// the capture's front, with a gap that says so: the end is incomplete and carries the capture's own cursor.
func TestRunOutputStream_EmptyFinishedTailRestartsAnImpossibleCursor(t *testing.T) {
	for name, cursor := range map[string]func(gen int64) string{
		"ahead of the total":  func(gen int64) string { return strconv.FormatInt(gen, 10) + ":5" },
		"another generation":  func(gen int64) string { return strconv.FormatInt(gen+7, 10) + ":0" },
		"another one, ahead":  func(gen int64) string { return strconv.FormatInt(gen+7, 10) + ":99" },
		"a lower generation":  func(gen int64) string { return "1:3" },
		"no cursor is intact": func(gen int64) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMemStream(t, types.RunRunning, persistOff)
			if ok, err := m.srv.casRunState(t.Context(), m.id, types.RunRunning, types.RunCompleted); !ok || err != nil {
				t.Fatalf("end the run: %v %v", ok, err)
			}
			m.srv.finishRunOutput(t.Context(), m.id)
			gen := m.srv.tailFor(m.id).gen
			cur := cursor(gen)
			frames := m.open(t, shortCtx(t, 10*time.Second), m.serve(t), cur).drain()
			last := frames[len(frames)-1]
			if last.event != "end" || last.end(t).Cursor != strconv.FormatInt(gen, 10)+":0" {
				t.Fatalf("frames = %+v, want an end at %d:0", frames, gen)
			}
			restarted := len(frames) == 2 && frames[0].event == "gap" && strings.Contains(frames[0].data, "restarted")
			if cur == "" {
				if len(frames) != 1 || !last.end(t).Complete {
					t.Fatalf("frames = %+v, want only a complete end", frames)
				}
				return
			}
			if !restarted || last.end(t).Complete {
				t.Fatalf("frames = %+v, want a restarted gap and an incomplete end", frames)
			}
		})
	}
}

// A final row for a capture the buffer was not yet on is adopted on that capture: the first authority read failed,
// the fence's read names B, and the row of B is the source from its first release. Deleting it before the next
// release ends the stream incomplete, with no line of it left and nothing read from anywhere else.
func TestRunOutputStream_FinalRowAdoptedAcrossAGenerationSwitchIsStillFenced(t *testing.T) {
	m, cf := newCaptureStream(t, types.RunRunning)
	slowRelease(t, 100*time.Millisecond)
	c := m.open(t, shortCtx(t, 30*time.Second), m.serve(t), "")
	gen := cf.gen.Load() + 1
	total := m.plantRow(12*runOutputStreamPend/100, func(r *store.RunOutput) { r.CaptureGen = &gen })
	cf.answer.Store(gen)
	cf.failN.Store(1) // the tick's first read of the generation fails, the fence's names B
	frames := []outFrame{mustNext(t, c)}
	m.mem.mu.Lock()
	delete(m.mem.rows, m.id)
	m.mem.mu.Unlock()
	frames = append(frames, c.drain()...)
	last := frames[len(frames)-1]
	if last.event != "end" || last.end(t).Complete {
		t.Fatalf("last frame %+v, want an incomplete end", last)
	}
	if n := delivered(t, frames); n == 0 || int64(n) >= total {
		t.Fatalf("delivered %d of %d bytes, want some but not all", n, total)
	}
	next := int64(-1)
	for _, f := range frames {
		if f.event != "output" {
			continue
		}
		d := f.line(t)
		if !strings.HasSuffix(d.Text, "\n") || (next >= 0 && d.Offset != next) {
			t.Fatalf("a line of another source, or a partial one, was released: %+v after %d", f, next)
		}
		next = d.Offset + int64(len(d.Text))
	}
}

// A finished tail with bytes, whose source the fence ends before anything was released (its memory TTL passed with
// the bytes buffered), ends incomplete at the cursor the reader sent: not at the capture's total, which would
// advertise the size of what was withheld and make a resume skip it.
func TestRunOutputStream_ForcedEndKeepsTheInputCursor(t *testing.T) {
	m := newMemStream(t, types.RunRunning, persistOff, func(c *Config) { c.ExecOutputTailTTL = time.Minute })
	slowRelease(t, 400*time.Millisecond)
	c := m.open(t, shortCtx(t, 10*time.Second), m.serve(t), "")
	time.Sleep(500 * time.Millisecond) // the first tick read the empty tail and is waiting on it
	m.write("abc\n")
	if ok, err := m.srv.casRunState(t.Context(), m.id, types.RunRunning, types.RunCompleted); !ok || err != nil {
		t.Fatalf("end the run: %v %v", ok, err)
	}
	m.srv.finishRunOutput(t.Context(), m.id)
	m.clock.advance(2 * time.Minute) // before the next release
	frames := c.drain()
	last := frames[len(frames)-1]
	if delivered(t, frames) != 0 || last.event != "end" || last.end(t).Complete || last.end(t).Cursor != "0:0" {
		t.Fatalf("frames = %+v, want an incomplete end at 0:0 and no output", frames)
	}
}
