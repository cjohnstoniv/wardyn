// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package guestagent

import (
	"context"
	"io"
	"os"
	"testing"
	"time"
)

// What an exited exec wrote reaches a session that takes it slowly, long after the wait is over: the copy is cut
// only once nothing is left to read, though the pipe is still held. Mutation: cut it when the wait is over.
func TestOutputCopySendsAllBeforeItIsCut(t *testing.T) {
	r, held, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer held.Close() // the process left behind
	if _, err := held.Write(make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	got := 0
	c := startCopy(r, func(r io.Reader) {
		buf := make([]byte, 1)
		for {
			n, err := r.Read(buf)
			if err != nil {
				return
			}
			got += n
			time.Sleep(outputIdle + 50*time.Millisecond) // a session that takes its time
		}
	})
	start := time.Now()
	c.wait(context.Background(), start)
	if took := time.Since(start); got != 5 || took > 3*time.Second {
		t.Fatalf("%d bytes sent when the copy was cut after %v, want all 5", got, took)
	}
	_, _ = held.Write([]byte("late"))
	<-c.done
	if got != 5 {
		t.Fatalf("%d bytes sent; the copy went on after it was cut", got)
	}
}

// A session that takes nothing for longer than the drain limit still gets all an exited exec wrote once it goes on.
// Mutation: cut the copy when the limit is over.
func TestOutputCopySendsAllToASessionThatPausedPastTheLimit(t *testing.T) {
	orig := outputDrainLimit
	outputDrainLimit = 50 * time.Millisecond
	t.Cleanup(func() { outputDrainLimit = orig })
	r, held, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer held.Close() // the process left behind
	if _, err := held.Write(make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	got := 0
	c := startCopy(r, func(r io.Reader) {
		buf := make([]byte, 1)
		for {
			n, err := r.Read(buf)
			if err != nil {
				return
			}
			if got += n; got == 1 {
				time.Sleep(4 * outputDrainLimit)
			}
		}
	})
	c.wait(context.Background(), time.Now())
	_, _ = held.Write([]byte("late"))
	<-c.done
	if got != 5 {
		t.Fatalf("%d bytes sent, want all 5 and nothing after the cut", got)
	}
}

// A process left behind that writes with no pause, or with pauses too short to cut at, does not keep the exec open:
// the copy is cut at the drain limit.
func TestOutputCopyCutsAWriterThatNeverPauses(t *testing.T) {
	orig := outputDrainLimit
	outputDrainLimit = 200 * time.Millisecond
	t.Cleanup(func() { outputDrainLimit = orig })
	for _, pause := range []time.Duration{0, 40 * time.Millisecond} {
		r, held, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stopped := make(chan struct{})
		go func() { // the process left behind
			defer close(stopped)
			for buf := make([]byte, 4096); ; time.Sleep(pause) {
				if _, err := held.Write(buf); err != nil {
					return
				}
			}
		}()
		c := startCopy(r, func(r io.Reader) { _, _ = io.Copy(io.Discard, r) })
		done := make(chan struct{})
		go func() { defer close(done); c.wait(context.Background(), time.Now()) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("pause %v: wait did not return", pause)
		}
		_ = r.Close()
		<-stopped
		_ = held.Close()
	}
}
