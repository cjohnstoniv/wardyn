// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package guestagent

import (
	"context"
	"io"
	"sync/atomic"
	"time"
)

// drainWait is how long an exec's output may keep draining after its process has exited: a process it left
// behind can still hold the terminal or the pipe.
const drainWait = 2 * time.Second

// outputIdle is how long a read of an exited exec's output must have waited for its copy to be cut: what the exec
// itself wrote is there to read at once, so nothing of it is left then, however slowly the session takes the rest.
const outputIdle = 100 * time.Millisecond

// outputCopy copies one output of an attached exec to its session.
type outputCopy struct {
	r    io.Reader
	born time.Time
	// reading is when the read in progress began (nanoseconds since born, from 1), 0 while what a read
	// returned is being sent, and copyCut once wait has given the copy up.
	reading atomic.Int64
	done    chan struct{}
}

const copyCut = -1

// startCopy runs send, which reads the copy it is given until it ends, on a goroutine of its own.
func startCopy(r io.Reader, send func(io.Reader)) *outputCopy {
	c := &outputCopy{r: r, born: time.Now(), done: make(chan struct{})}
	go func() { defer close(c.done); send(c) }()
	return c
}

func (c *outputCopy) Read(p []byte) (int, error) {
	began := int64(time.Since(c.born)) + 1
	c.reading.Store(began)
	n, err := c.r.Read(p)
	if !c.reading.CompareAndSwap(began, 0) {
		return 0, io.EOF // cut meanwhile: the session has its exit code and takes no more
	}
	return n, err
}

// wait returns once the copy has ended, or, past until or once the session is gone, once it only waits for a process
// the exec left behind; nothing more is sent then. The exec's process must have exited.
// ponytail: a process left behind that writes without a pause is copied until it ends or the session does.
func (c *outputCopy) wait(session context.Context, until time.Time) {
	t := time.NewTicker(outputIdle / 2)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
		}
		began := c.reading.Load()
		idle := began > 0 && time.Since(c.born)-time.Duration(began) >= outputIdle
		if idle && (time.Now().After(until) || session.Err() != nil) && c.reading.CompareAndSwap(began, copyCut) {
			return
		}
	}
}
