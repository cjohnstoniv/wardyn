// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
)

// A sink message's handling outside the receiver's accounting lock: decoding it and looking its connection's run up,
// which can wait on Docker, come before the accounting step (gvisorConn.step), so a stop never waits on them.

// receive handles one sink message that fit the buffer: decoded and, for a connection still to bind, its run looked
// up, both before the accounting step, then accounted for in it.
func (c *gvisorConn) receive(ctx context.Context, msg []byte) {
	m := decodeGvisorMessage(msg)
	var run uuid.UUID
	found := false
	if m.decoded {
		run, found = c.lookup(ctx, m.point.ContainerID)
	}
	admitted := c.step(func() {
		c.message(m, run, found)
		c.reportDrop(false)
	})
	c.dropUnadmitted(admitted || !m.counted())
}

// dropUnadmitted counts a message read after the receiver stopped (step did not admit it) in the receiver's
// dropped_unmapped: the run's lost row is already taken, so it is in no run's totals and is not written.
func (c *gvisorConn) dropUnadmitted(admitted bool) {
	if !admitted {
		c.r.unmapped.Add(1)
	}
}

// gvisorMessage is one sink message as decoded before its accounting step.
type gvisorMessage struct {
	header  bool   // the header parsed; when false the message is lost
	dropped uint64 // runsc's dropped count from the header
	unknown bool   // a point kind this receiver does not read: neither written nor lost
	point   groundtruth.GvisorPoint
	decoded bool // point decoded; with header and not unknown, false means it is lost
}

// counted reports whether message would write or lose m: a point kind it reads that names a container, or one it
// cannot decode. A kind it does not read, and a point that maps to no container, it neither writes nor counts.
func (m gvisorMessage) counted() bool {
	return !m.unknown && (!m.decoded || m.point.Maps())
}

func decodeGvisorMessage(msg []byte) gvisorMessage {
	hdr, payload, err := groundtruth.ParseGvisorMessage(msg)
	if err != nil {
		return gvisorMessage{}
	}
	m := gvisorMessage{header: true, dropped: uint64(hdr.Dropped)}
	p, err := groundtruth.DecodeGvisorPoint(hdr.MessageType, payload)
	switch {
	case groundtruth.IsGvisorUnknown(err):
		m.unknown = true
	case err == nil:
		m.point, m.decoded = p, true
	}
	return m
}

// lookup takes named, the container a decoded point names ("" on an idle tick), as an unbound connection's candidate
// when it has none, and looks the candidate's run up for the bind. It runs before the accounting step and outside
// every lock: the correlator may wait on a Docker query (up to dockerRefreshTimeout), which ctx ends, and a stop never
// waits on it.
func (c *gvisorConn) lookup(ctx context.Context, named string) (uuid.UUID, bool) {
	if c.bound || c.refused {
		return uuid.Nil, false
	}
	if c.candidate == "" && dockerContainerID.MatchString(named) {
		c.candidate = named
	}
	if c.candidate == "" {
		return uuid.Nil, false
	}
	return c.r.runFor(ctx, c.candidate)
}
