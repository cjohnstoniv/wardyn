// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package main

import (
	"io"
	"strings"
	"testing"
)

// Build output is untrusted: one endless line with no newline used to grow the
// sink's pending buffer without bound inside wardynd. The pending partial line is
// now capped, and a line within the cap is still held until its newline arrives.
func TestSlogLineWriter_PendingLineIsBounded(t *testing.T) {
	w := &slogLineWriter{}
	chunk := []byte(strings.Repeat("x", 1<<10))
	for i := 0; i < 64; i++ { // 64 KiB with no newline
		if n, err := w.Write(chunk); err != nil || n != len(chunk) {
			t.Fatalf("Write = %d, %v", n, err)
		}
		if len(w.buf) > maxSlogLineBytes+len(chunk) {
			t.Fatalf("pending buffer is %d bytes after %d KiB of one line; want it capped near %d", len(w.buf), i+1, maxSlogLineBytes)
		}
	}

	buf := captureSlog(t)
	w = &slogLineWriter{}
	if _, err := w.Write([]byte("short part, ")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("then the rest\n")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "short part, then the rest") {
		t.Errorf("a line within the cap was not joined across writes: %s", buf.String())
	}
}

// Two builds' partial writes are assembled apart: each build's unfinished line
// ends in that build's own record, and a build that ends without a newline emits
// its final fragment exactly once, when its sink is flushed.
func TestBuildLogSink_PartialLinesStaySeparatePerBuild(t *testing.T) {
	buf := captureSlog(t)
	var callerA strings.Builder
	sinkA, flushA := buildLogSink(&callerA)
	sinkB, flushB := buildLogSink(nil)

	for _, w := range []struct {
		sink io.Writer
		text string
	}{{sinkA, "build A: par"}, {sinkB, "build B: other "}, {sinkA, "tial\nbuild A: no newline"}, {sinkB, "output"}} {
		if _, err := io.WriteString(w.sink, w.text); err != nil {
			t.Fatal(err)
		}
	}
	flushA()
	flushA()
	flushB()

	out := buf.String()
	for _, want := range []string{"envbuild: build A: partial", "envbuild: build A: no newline", "envbuild: build B: other output"} {
		if got := strings.Count(out, want); got != 1 {
			t.Errorf("%q appears %d times in the operator log, want 1:\n%s", want, got, out)
		}
	}
	if strings.Contains(out, "A: par build B") || strings.Contains(out, "B: other build A") {
		t.Errorf("one build's fragment was joined to the other's output:\n%s", out)
	}
	if !strings.Contains(callerA.String(), "build A: partial\nbuild A: no newline") {
		t.Errorf("the caller's sink did not receive the build's bytes: %q", callerA.String())
	}
}
