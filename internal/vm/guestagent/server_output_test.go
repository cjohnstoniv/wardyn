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
