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

// outputDrainLimit is how long past its drain wait a copy may go on, for a process the exec left behind that writes
// with no pause of outputIdle. The copy still goes on until all the exec itself wrote is sent, however slowly the
// session takes it: until outputHeld bytes were read since, or a read waited for limitIdle.
var outputDrainLimit = 30 * time.Second

const (
	// outputHeld is the most a pipe or a terminal can hold of what an exited exec wrote: what an unprivileged
	// process may raise a pipe to.
	outputHeld = 1 << 20
	limitIdle  = outputIdle / 10
)

// outputCopy copies one output of an attached exec to its session.
type outputCopy struct {
	r    io.Reader
	born time.Time
	// reading is when the read in progress began (nanoseconds since born, from 1), 0 while what a read
	// returned is being sent, and copyCut once wait has given the copy up.
	reading atomic.Int64
	read    atomic.Int64 // bytes read so far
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
	if !c.reading.CompareAndSwap(0, began) {
		return 0, io.EOF // cut while the last read was being sent
	}
	n, err := c.r.Read(p)
	c.read.Add(int64(n))
	if !c.reading.CompareAndSwap(began, 0) {
		return 0, io.EOF // cut meanwhile: the session has its exit code and takes no more
	}
	return n, err
}

// wait returns once the copy has ended, or, past until or once the session is gone, once it only waits for a process
// the exec left behind, or past outputDrainLimit; nothing more is sent after it returns. The exec's process must have
// exited. A session that stays and takes nothing is waited for: its exit code comes behind the output.
func (c *outputCopy) wait(session context.Context, until time.Time) {
	t := time.NewTicker(outputIdle / 2)
	defer t.Stop()
	last, base := until.Add(outputDrainLimit), c.read.Load()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
		}
		limit := time.Now().After(last)
		if limit && c.read.Load()-base >= outputHeld {
			if c.reading.Swap(copyCut) == 0 {
				<-c.done // a send is in progress: the next read ends the copy
			}
			return
		}
		wait := outputIdle
		if limit {
			wait = limitIdle
		}
		began := c.reading.Load()
		idle := began > 0 && time.Since(c.born)-time.Duration(began) >= wait
		if idle && (time.Now().After(until) || session.Err() != nil) && c.reading.CompareAndSwap(began, copyCut) {
			return
		}
	}
}
