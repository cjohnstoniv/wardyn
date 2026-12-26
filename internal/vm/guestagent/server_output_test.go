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
	cut := c.wait(context.Background(), start, start.Add(outputDrainLimit), 0)
	if took := time.Since(start); cut || got != 5 || took > 3*time.Second {
		t.Fatalf("%d bytes sent when the copy was cut (%v) after %v, want all 5 and nothing lost", got, cut, took)
	}
	_, _ = held.Write([]byte("late"))
	<-c.done
	if got != 5 {
		t.Fatalf("%d bytes sent; the copy went on after it was cut", got)
	}
}

// A process left behind that writes with no pause, or with pauses too short to cut at, does not keep the exec open:
// the copy is cut at the drain limit, however little it writes, and wait says so.
func TestOutputCopyCutsAWriterThatNeverPauses(t *testing.T) {
	for _, w := range []struct {
		size  int
		pause time.Duration
	}{{4096, 0}, {1, 5 * time.Millisecond}, {4096, 40 * time.Millisecond}} {
		r, held, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stopped := make(chan struct{})
		go func() { // the process left behind
			defer close(stopped)
			for buf := make([]byte, w.size); ; time.Sleep(w.pause) {
				if _, err := held.Write(buf); err != nil {
					return
				}
			}
		}()
		c := startCopy(r, func(r io.Reader) { _, _ = io.Copy(io.Discard, r) })
		cut := make(chan bool, 1)
		go func() { cut <- c.wait(context.Background(), time.Now(), time.Now().Add(200*time.Millisecond), 0) }()
		select {
		case cut := <-cut:
			if !cut {
				t.Errorf("%+v: wait did not say the output was cut", w)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%+v: wait did not return", w)
		}
		_ = r.Close()
		<-stopped
		_ = held.Close()
	}
}

// The read that is cut may hold bytes that were in the pipe already, so wait never calls such an output whole.
func TestOutputCopyCutDuringAReadIsReported(t *testing.T) {
	r, held, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer held.Close()
	got, reading, cutNow := 0, make(chan struct{}), make(chan struct{})
	c := startCopy(readFunc(func(p []byte) (int, error) { close(reading); <-cutNow; return r.Read(p) }), func(r io.Reader) {
		n, _ := io.Copy(io.Discard, r)
		got = int(n)
	})
	if _, err := held.Write([]byte("tail")); err != nil {
		t.Fatal(err)
	}
	<-reading
	// The limit is past and the drain wait is not, so the cut is the limit's however late wait looks.
	cut := c.wait(context.Background(), time.Now().Add(time.Hour), time.Now(), 0)
	close(cutNow)
	<-c.done
	if !cut || got != 0 {
		t.Fatalf("cut %v with %d bytes sent, want a reported cut and none", cut, got)
	}
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }
