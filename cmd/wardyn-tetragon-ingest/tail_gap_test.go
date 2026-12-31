// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// lineMapper maps every line to one event whose target is the line, and keeps them.
type lineMapper struct {
	mu    sync.Mutex
	lines []string
}

func (m *lineMapper) MapLine(line []byte) (types.AuditEvent, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lines = append(m.lines, string(line))
	return types.AuditEvent{Target: string(line)}, true
}

func (m *lineMapper) got() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.lines, ",")
}

// failingReader reads up to limit bytes of r, then fails while fails is above zero.
type failingReader struct {
	r     io.Reader
	limit int64
	fails *int
	onErr func()
}

func (f *failingReader) Read(p []byte) (int, error) {
	if *f.fails > 0 {
		if f.limit == 0 {
			*f.fails--
			f.onErr()
			return 0, errors.New("input/output error")
		}
		p = p[:min(int64(len(p)), f.limit)]
	}
	n, err := f.r.Read(p)
	f.limit -= int64(n)
	return n, err
}

// startTail tails path, reading each open of it through wrap, and returns the lines mapped and the sink. An open
// whose wrap answers nil fails its seek.
func startTail(t *testing.T, path string, wrap func(io.Reader) io.Reader) (*lineMapper, *eventSink) {
	t.Helper()
	readWas, pauseWas := exportReader, exportRetryPause
	exportReader = func(f *os.File, at int64) (io.Reader, error) {
		r := wrap(f)
		if r == nil {
			return f, errors.New("invalid seek")
		}
		_, err := readWas(f, at)
		return r, err
	}
	exportRetryPause = time.Millisecond
	mapper, sink := &lineMapper{}, &eventSink{ch: make(chan types.AuditEvent, 64), observedByKind: map[string]uint64{}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); tailExport(ctx, path, mapper, sink) }()
	t.Cleanup(func() {
		cancel()
		<-done
		exportReader, exportRetryPause = readWas, pauseWas
	})
	return mapper, sink
}

func waitLines(t *testing.T, m *lineMapper, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for m.got() != want {
		if time.Now().After(deadline) {
			t.Fatalf("mapped lines = %q, want %q", m.got(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A read error in the middle of a line loses nothing: the tail reads on from where it stopped, lines written
// while it was not reading included, and maps no line twice.
func TestTailExport_ResumesAfterReadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	if err := os.WriteFile(path, []byte("history\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opened := make(chan struct{}, 8)
	fails := 2
	mapper, sink := startTail(t, path, func(r io.Reader) io.Reader {
		opened <- struct{}{}
		limit := int64(6) // "one\ntw", then the error
		if len(opened) > 1 {
			limit = 0
		}
		return &failingReader{r: r, limit: limit, fails: &fails, onErr: func() {
			if fails == 1 {
				appendLine(t, path, "three\n")
			}
		}}
	})
	<-opened
	opened <- struct{}{}
	appendLine(t, path, "one\ntwo\n")
	waitLines(t, mapper, "one,two,three")
	if got := sink.skipped.Load(); got != uint64(len("history\n")) {
		t.Errorf("skipped = %d bytes, want the %d the file held at the start", got, len("history\n"))
	}
	if got := sink.droppedCount(); got != 0 {
		t.Errorf("dropped = %d, want 0", got)
	}
}

// A spot that stays unreadable is skipped, counted, and does not blind the tail to what follows.
func TestTailExport_SkipsAnUnreadableSpotAndCountsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	opened := make(chan struct{}, 32)
	fails := maxReadFails
	missing := &signalWriter{want: "cannot open export file", ch: make(chan struct{})}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(missing, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	mapper, sink := startTail(t, path, func(r io.Reader) io.Reader {
		opened <- struct{}{}
		return &failingReader{r: r, fails: &fails, onErr: func() {}}
	})
	select {
	case <-missing.ch: // the tail has looked and found no file, so it reads from the start
	case <-time.After(5 * time.Second):
		t.Fatal("the tail never reported the missing export")
	}
	if err := os.WriteFile(path+".new", []byte("lost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for sink.skipped.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	appendLine(t, path, "next\n")
	waitLines(t, mapper, "next")
	if sink.skipped.Load() != uint64(len("lost\n")) || sink.droppedCount() != 1 {
		t.Errorf("skipped = %d bytes, dropped = %d, want %d and 1", sink.skipped.Load(), sink.droppedCount(), len("lost\n"))
	}
}

// Read errors on one file do not count against the file that replaces it: one more error there is retried.
func TestTailExport_RotationStartsTheReadErrorCountAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	writeFile(t, path, "history\n")
	writeFile(t, path+".new", "one\ntwo\n")
	fails := maxReadFails
	mapper, sink := startTail(t, path, func(r io.Reader) io.Reader {
		return &failingReader{r: r, fails: &fails, onErr: func() {
			if fails == 1 { // the last error is the new file's first
				renameNew(t, path)
			}
		}}
	})
	waitLines(t, mapper, "one,two")
	if sink.skipped.Load() != uint64(len("history\n")) || sink.droppedCount() != 0 {
		t.Errorf("skipped = %d bytes, dropped = %d, want %d and 0", sink.skipped.Load(), sink.droppedCount(), len("history\n"))
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Error(err)
	}
}

func renameNew(t *testing.T, path string) {
	t.Helper()
	if err := os.Rename(path+".new", path); err != nil {
		t.Error(err)
	}
}

// After a read error in the middle of a line, the tail keeps its place unless the file is known to be another one or
// to hold other bytes.
func TestTailExport_KeepsItsPlaceUntilTheNextIsKnown(t *testing.T) {
	const history = "history\n"
	goesOn := func(t *testing.T, path string) { appendLine(t, path, "three\n") }
	refilled := func(t *testing.T, path string) { writeFile(t, path, "new-1\nnew-2\nnew-3\n") } // past the old offset
	for _, c := range []struct {
		name             string
		closed, seekFail bool // the old handle answers nothing more; the first reopen cannot seek
		then             func(t *testing.T, path string)
		want             string
		skipped, dropped int
	}{
		{"old handle fails", true, false, goesOn, "one,two,three", len(history), 0},
		{"seek fails", false, true, goesOn, "one,two,three", len(history), 0},
		{"old handle fails, rotated", true, false, renameNew, "one,new", len(history + "tw"), 1},
		{"truncated and refilled", false, false, refilled, "one,new-1,new-2,new-3", len(history + "tw"), 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tetragon.log")
			writeFile(t, path, history)
			writeFile(t, path+".new", "new\n")
			opened := make(chan struct{}, 8)
			opens, fails := 0, 1
			mapper, sink := startTail(t, path, func(r io.Reader) io.Reader {
				opens++
				opened <- struct{}{}
				if c.seekFail && opens == 2 {
					return nil
				}
				return &failingReader{r: r, limit: 6, fails: &fails, onErr: func() { // after "one\ntw"
					if c.closed {
						_ = r.(*os.File).Close()
					}
					c.then(t, path)
				}}
			})
			<-opened
			appendLine(t, path, "one\ntwo\n")
			waitLines(t, mapper, c.want)
			if sink.skipped.Load() != uint64(c.skipped) || sink.droppedCount() != uint64(c.dropped) {
				t.Errorf("skipped = %d bytes, dropped = %d, want %d and %d", sink.skipped.Load(), sink.droppedCount(), c.skipped, c.dropped)
			}
		})
	}
}

// An export filled again past the old offset while the tail waits for more is read from its start.
func TestTailExport_ReadsAFileRefilledWhileIdleFromItsStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	writeFile(t, path, "history\n")
	opened := make(chan struct{}, 8)
	mapper, _ := startTail(t, path, func(r io.Reader) io.Reader {
		opened <- struct{}{}
		return r
	})
	<-opened
	appendLine(t, path, "one\n")
	waitLines(t, mapper, "one")
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("new-1\nnew-2\nnew-3\n"); err != nil { // no truncate, so the tail never sees it shorter
		t.Fatal(err)
	}
	waitLines(t, mapper, "one,new-1,new-2,new-3")
}

// eofReader runs atEOF after a read of r finds its end, and before the tail hears of it.
type eofReader struct {
	r     io.Reader
	atEOF func()
}

func (e *eofReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if n == 0 && errors.Is(err, io.EOF) {
		e.atEOF()
	}
	return n, err
}

// Lines written to the export between the read that found its end and the rename are read from the old file
// before the new one, and a second rename during that read does not lose the file between.
func TestTailExport_ReadsWhatARenamedFileGotAfterItsLastRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tetragon.log")
	writeFile(t, path, "history\n")
	opened := make(chan struct{}, 8)
	var rotations atomic.Int32
	mapper, sink := startTail(t, path, func(r io.Reader) io.Reader {
		opened <- struct{}{}
		return &eofReader{r: r, atEOF: func() {
			left := rotations.Load()
			if left == 0 {
				return
			}
			appendLine(t, path, fmt.Sprintf("late-%d\n", left))
			if err := os.Rename(path, fmt.Sprintf("%s.%d", path, left)); err != nil {
				t.Error(err)
			}
			writeFile(t, path, "new\n")
			rotations.Add(-1)
		}}
	})
	<-opened
	appendLine(t, path, "one\n")
	waitLines(t, mapper, "one")
	rotations.Store(2)
	waitLines(t, mapper, "one,late-2,new,late-1,new")
	if got := sink.droppedCount(); got != 0 {
		t.Errorf("dropped = %d, want 0", got)
	}
}

// A file that took the export's name and lost it again, with none in its place yet, is read all the same.
func TestTailExport_ReadsAFileRenamedAwayWithNoneInItsPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	writeFile(t, path, "history\n")
	opened := make(chan struct{}, 8)
	var renames atomic.Int32
	mapper, sink := startTail(t, path, func(r io.Reader) io.Reader {
		opened <- struct{}{}
		return &eofReader{r: r, atEOF: func() {
			switch renames.Add(-1) {
			case 1: // the read that finds the end of the first file
				if err := os.Rename(path, path+".1"); err != nil {
					t.Error(err)
				}
				writeFile(t, path, "new\n")
			case 0: // its last read
				if err := os.Rename(path, path+".2"); err != nil {
					t.Error(err)
				}
			}
		}}
	})
	<-opened
	appendLine(t, path, "one\n")
	waitLines(t, mapper, "one")
	renames.Store(2)
	waitLines(t, mapper, "one,new")
	writeFile(t, path, "next\n")
	waitLines(t, mapper, "one,new,next")
	if got := sink.droppedCount(); got != 0 {
		t.Errorf("dropped = %d, want 0", got)
	}
}

// A file that takes the export's name just after the tail found none there is held open at once, so it is read even
// when it is renamed away while the old file has its last read.
func TestTailExport_HoldsAFileThatAppearsInTheGapOfARename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	writeFile(t, path, "history\n")
	var steps atomic.Int32
	t.Cleanup(func() { openExport = os.Open })
	openExport = func(name string) (*os.File, error) {
		f, err := os.Open(name)
		if errors.Is(err, os.ErrNotExist) && steps.Load() == 1 {
			writeFile(t, path, "new\n")
		}
		return f, err
	}
	opened := make(chan struct{}, 8)
	mapper, sink := startTail(t, path, func(r io.Reader) io.Reader {
		opened <- struct{}{}
		return &eofReader{r: r, atEOF: func() {
			switch steps.Add(-1) {
			case 1: // the read that finds the end of the first file
				if err := os.Rename(path, path+".1"); err != nil {
					t.Error(err)
				}
			case 0: // its last read
				if err := os.Rename(path, path+".2"); err != nil {
					t.Error(err)
				}
				writeFile(t, path, "next\n")
			}
		}}
	})
	<-opened
	appendLine(t, path, "one\n")
	waitLines(t, mapper, "one")
	steps.Store(2)
	waitLines(t, mapper, "one,new,next")
	if got := sink.droppedCount(); got != 0 {
		t.Errorf("dropped = %d, want 0", got)
	}
}

// A file truncated in place is not taken for a renamed one, which would be read to its end again before it is read
// from its start.
func TestRotatedTellsARenameFromATruncation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetragon.log")
	writeFile(t, path, "0123456789")
	opened, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(what string, wantRenamed, wantIs bool) {
		t.Helper()
		next, renamed, is := rotated(opened, 10, path)
		if next != nil {
			_ = next.Close()
		}
		if renamed != wantRenamed || is != wantIs || (next != nil) != wantIs {
			t.Errorf("%s: renamed %v, rotated %v, held open %v; want %v, %v, %v", what, renamed, is, next != nil, wantRenamed, wantIs, wantIs)
		}
	}
	check("unchanged", false, false)
	writeFile(t, path, "01234")
	check("truncated in place", false, true)
	writeFile(t, path+".new", "0123456789ab")
	renameNew(t, path)
	check("renamed", true, true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check("gone", false, false)
}

// What a rotated file still held past the last read is counted; a file truncated in place is read from its start.
func TestReopenAt(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) *os.File {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if _, err := f.WriteString(body); err != nil {
			t.Fatal(err)
		}
		return f
	}
	old, next := write("old", "0123456789"), write("next", "0123456789")
	opened, err := old.Stat()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name      string
		cur       *os.File
		pos       int64
		same      bool
		readFails int
		at        int64
		keep      bool
		unread    int64
	}{
		{"read error", old, 4, true, 1, 4, true, 0},
		{"read errors past the limit", old, 4, true, maxReadFails, 10, false, 6},
		{"truncated in place", old, 4, false, 0, 0, false, 0},
		{"read error, then truncated", old, 14, true, 1, 0, false, 0},
		{"rotated", next, 10, false, 0, 0, false, 0},
		{"rotated with a rest unread", next, 4, true, 1, 0, false, 6},
	} {
		fi, err := c.cur.Stat()
		if err != nil {
			t.Fatal(err)
		}
		place := exportPlace{f: old, opened: opened, pos: c.pos, readFails: c.readFails}
		if got, want := place.reopenAt(fi, c.same), (resumption{at: c.at, keep: c.keep, unread: c.unread}); got != want {
			t.Errorf("%s: %+v, want %+v", c.name, got, want)
		}
	}
}
