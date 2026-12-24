// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// startTail tails path, reading each open of it through wrap, and returns the lines mapped and the sink.
func startTail(t *testing.T, path string, wrap func(io.Reader) io.Reader) (*lineMapper, *eventSink) {
	t.Helper()
	readWas, pauseWas := exportReader, exportRetryPause
	exportReader = func(f *os.File) io.Reader { return wrap(f) }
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
	mapper, sink := startTail(t, path, func(r io.Reader) io.Reader {
		opened <- struct{}{}
		return &failingReader{r: r, fails: &fails, onErr: func() {}}
	})
	time.Sleep(20 * time.Millisecond) // the tail has looked and found no file, so it reads from the start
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
	for _, c := range []struct {
		name      string
		cur       *os.File
		pos       int64
		resume    bool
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
		if at, keep, unread := reopenAt(old, fi, c.pos, c.resume, c.readFails); at != c.at || keep != c.keep || unread != c.unread {
			t.Errorf("%s: at %d keep %v unread %d, want %d %v %d", c.name, at, keep, unread, c.at, c.keep, c.unread)
		}
	}
}
