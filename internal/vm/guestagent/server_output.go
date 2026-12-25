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

// outputDrainLimit is how long past its drain wait an exited exec's output may go on at all, whether a process the exec
// left behind keeps writing or the session takes it slowly.
var outputDrainLimit = 30 * time.Second

// outputCut is what a session is told, ahead of the exit code, when its output was cut at that limit.
const outputCut = "\r\nwardyn: the command has exited, but its output did not end. The rest was cut off.\r\n"

// outputCopy copies one output of an attached exec to its session.
type outputCopy struct {
	r    io.Reader
	born time.Time
	// reading is when the read in progress began (nanoseconds since born, from 1), 0 while what a read
	// returned is being sent, and copyCut once wait has given the copy up.
	reading atomic.Int64
	done    chan struct{}
	sending bool // once wait has cut the copy: what its last read returned was still being sent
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
	if !c.reading.CompareAndSwap(began, 0) {
		return 0, io.EOF // cut meanwhile: the session has its exit code and takes no more
	}
	return n, err
}

// wait returns once the copy has ended, or, past until or once the session is gone, once it only waits for a process
// the exec left behind. At last the copy is cut whatever it does, and cut says so: some of the output may be lost. No
// read is sent after wait returns, but one may still be on its way (sending). The exec's process must have exited.
func (c *outputCopy) wait(session context.Context, until, last time.Time) (cut bool) {
	t := time.NewTicker(outputIdle / 2)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return false
		case <-t.C:
		}
		began := c.reading.Load()
		idle := began > 0 && time.Since(c.born)-time.Duration(began) >= outputIdle
		if idle && (time.Now().After(until) || session.Err() != nil) && c.reading.CompareAndSwap(began, copyCut) {
			return false
		}
		if time.Now().After(last) {
			c.sending = c.reading.Swap(copyCut) == 0
			return true
		}
	}
}

// drain waits for the copies of an exited exec's output, and tells a session whose output was cut, on the stream
// notice. A session that does not take what is left to send, the exit code included, within drainWait of the cut has
// its stream reset: it gets an error in place of the exit code.
func (f *frameWriter) drain(session context.Context, copies []*outputCopy, notice byte) {
	until, cut := time.Now().Add(drainWait), false
	for _, c := range copies {
		cut = c.wait(session, until, until.Add(outputDrainLimit)) || cut
	}
	if !cut {
		return
	}
	_ = f.rc.SetWriteDeadline(time.Now().Add(drainWait))
	for _, c := range copies {
		if c.sending {
			<-c.done
		}
	}
	_ = f.frame(notice, []byte(outputCut))
}
